"""Voice-note transcription shared by the MCP tool and ingest worker.

The existing WHISPER_URL or WHISPER_BIN/MODEL whisper.cpp backends remain the
default, with their existing language and failure semantics. The opt-in
openai_compatible provider reimplements upstream VGP #247 against this fork:
an explicit endpoint, no ambient credentials/proxies/redirects/fallbacks,
bounded multipart uploads and provider/model notes. Remote endpoints receive
only transcoded metadata-free mono Opus chunks, never the original file bytes.
"""

from __future__ import annotations

import asyncio
import json
import math
import os
import re
import shutil
import stat
import subprocess
import tempfile
import threading
import time
import unicodedata
import wave
from collections import OrderedDict
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, replace
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any
from urllib.parse import quote, quote_plus, urlsplit

import httpx

from audio import ffmpeg_timeout_s
from tool_policy import parse_bool_env

DEFAULT_LANGUAGE = "pt"
DEFAULT_TIMEOUT_S = 300
ON_INGEST_ENV = "TRANSCRIBE_ON_INGEST"
# Budget for the liveness probe behind bridge_status: long enough for a
# whisper-server container on the same host, short enough that a status call
# never feels like it hung.
STATUS_PROBE_TIMEOUT_S = 2.0
# Statuses that are about the deployment rather than about this audio, so the
# caller retries instead of parking the file (issue #377): 404/405/501 are what
# a WHISPER_URL missing its /inference path answers for every file, 502/503/504
# what a server still loading its model (or a proxy in front of a dead one)
# answers. A plain 500 is left out on purpose: whisper.cpp reports an inference
# it could not finish that way, which *is* about the file it was given.
OUTAGE_STATUSES = frozenset({404, 405, 501, 502, 503, 504})
HTTP_UPLOAD_LIMIT = 25_000_000
HTTP_RESPONSE_LIMIT = 1024 * 1024
MAX_HTTP_AUDIO_BYTES = 256 * 1024 * 1024
MAX_HTTP_AUDIO_SECONDS = 24 * 60 * 60
CHAT_CONTEXT_BEFORE = 12
CHAT_CONTEXT_AFTER = 4
CHAT_CONTEXT_MAX_TERMS = 16
CHAT_CONTEXT_MAX_CHARS = 240
CHAT_CONTEXT_MAX_TERM_CHARS = 48
CHAT_CONTEXT_MAX_MESSAGE_CHARS = 4096
_URL_RE = re.compile(r"(?i)\b(?:https?://|www\.)\S+")
_EMAIL_OR_JID_RE = re.compile(r"(?<![\w.+-])[\w.+-]+@\S+")
_NUMERIC_MENTION_RE = re.compile(r"(?<!\w)@\d+\b")
_SENTENCE_SPLIT_RE = re.compile(r"(?:[\n!?;:]+|\.(?:\s+|$))")
_WORD_RE = re.compile(r"[^\W\d_](?:[^\W_]|[-'.](?=[^\W_]))*")
_ANSI_ESCAPE_RE = re.compile(r"\x1b\[[0-9;?]*[ -/]*[@-~]")
_activity_lock = threading.Lock()
_activity: OrderedDict[tuple[str, str | None, str | None], dict[str, datetime]] = OrderedDict()


class TranscriptionError(RuntimeError):
    """Raised when no backend is configured or the backend fails."""


class BackendUnavailableError(TranscriptionError):
    """The backend could not be asked at all — nothing to do with this file.

    A connection that was refused, reset or never established on ``WHISPER_URL``,
    one of ``OUTAGE_STATUSES`` from it, a ``WHISPER_BIN`` or model that is not
    there, no backend at all, no ffmpeg on PATH: the same call succeeds as soon
    as the deployment is whole again. Callers that remember failures must not
    remember these — the background worker (``transcribe_worker.py``) writes no
    ``transcript_error`` note for one, so the file is tried again next interval
    instead of being parked for ever (issue #377). Everything else the backend
    says is about this file (it could not be decoded, it timed out, it produced
    no text, whisper exited non-zero) and stays a plain ``TranscriptionError``.
    """


@dataclass(frozen=True)
class WhisperConfig:
    url: str | None
    binary: str | None
    model: str | None
    language: str
    timeout_s: int
    provider: str = "whisper_cpp"
    probe_timeout_s: float = 5.0
    probe_error: str | None = None

    @property
    def backend(self) -> str | None:
        if self.provider == "openai_compatible":
            return "openai_compatible" if self.url and self.model else None
        if self.url:
            return "server"
        if self.binary:
            return "cli"
        return None


def _env_reader(env: Mapping[str, str] | None) -> Callable[[str], str | None]:
    """Reader over ``env`` (or ``os.environ``) returning None for blank values."""
    source: Mapping[str, str] = os.environ if env is None else env

    def get(name: str) -> str | None:
        value = (source.get(name) or "").strip()
        return value or None

    return get


def load_config(env: Mapping[str, str] | None = None) -> WhisperConfig:
    """Read the WHISPER_* variables (from ``env`` or ``os.environ``)."""
    get = _env_reader(env)

    provider = get("WHATSAPP_TRANSCRIPTION_PROVIDER") or "whisper_cpp"
    if provider not in ("whisper_cpp", "openai_compatible"):
        raise BackendUnavailableError("WHATSAPP_TRANSCRIPTION_PROVIDER must be whisper_cpp or openai_compatible")

    timeout_raw = get("WHISPER_TIMEOUT_S")
    try:
        timeout_s = int(timeout_raw) if timeout_raw else DEFAULT_TIMEOUT_S
    except ValueError:
        raise TranscriptionError(f"Invalid WHISPER_TIMEOUT_S={timeout_raw!r}; must be an integer") from None
    if timeout_s <= 0:
        raise TranscriptionError(f"Invalid WHISPER_TIMEOUT_S={timeout_raw!r}; must be positive")
    if provider == "openai_compatible":
        probe_timeout_s, probe_error = 5.0, None
        try:
            probe_timeout_s = float(get("WHATSAPP_TRANSCRIPTION_PROBE_TIMEOUT_S") or "5")
            if not math.isfinite(probe_timeout_s) or probe_timeout_s <= 0:
                raise ValueError
        except ValueError:
            probe_timeout_s = 5.0
            probe_error = "WHATSAPP_TRANSCRIPTION_PROBE_TIMEOUT_S must be finite and positive"
        url, model = get("WHATSAPP_TRANSCRIPTION_URL"), get("WHATSAPP_TRANSCRIPTION_MODEL")
        if not url or not model:
            raise BackendUnavailableError(
                "HTTP transcription requires WHATSAPP_TRANSCRIPTION_URL and WHATSAPP_TRANSCRIPTION_MODEL"
            )
        try:
            parts = urlsplit(url)
            valid = (
                parts.scheme in ("http", "https")
                and parts.hostname
                and not parts.username
                and not parts.password
                and not parts.fragment
            )
            parts.port
        except ValueError:
            valid = False
        if not valid:
            raise BackendUnavailableError(
                "WHATSAPP_TRANSCRIPTION_URL must be a full HTTP(S) endpoint without credentials"
            )
        return WhisperConfig(
            url,
            None,
            model,
            get("WHATSAPP_TRANSCRIPTION_LANGUAGE") or "auto",
            timeout_s,
            provider,
            probe_timeout_s,
            probe_error,
        )
    return WhisperConfig(
        url=get("WHISPER_URL"),
        binary=get("WHISPER_BIN"),
        model=get("WHISPER_MODEL"),
        language=get("WHISPER_LANGUAGE") or DEFAULT_LANGUAGE,
        timeout_s=timeout_s,
    )


def describe_setup_help() -> str:
    return (
        "No whisper backend configured. Set WHISPER_URL to a whisper.cpp server inference endpoint "
        "(e.g. http://whisper:8178/inference, a whisper.cpp server you run; docs/DOCKER.md), "
        "or WHISPER_BIN=/path/to/whisper-cli together with WHISPER_MODEL=/path/to/ggml-small.bin."
    )


def probe_server(url: str, timeout_s: float = STATUS_PROBE_TIMEOUT_S) -> bool:
    """Is something answering HTTP at ``WHISPER_URL``?

    A HEAD on the configured URL itself, path included: whisper-server only
    handles POST there, so any answer (404, 405, 200) proves it is routed and
    listening, while a reverse proxy that serves an unrelated app at ``/`` no
    longer counts as a working backend. No body is sent or read, so the probe
    stays cheap enough for ``bridge_status``; only a transport failure or a
    timeout counts as unreachable.
    """
    try:
        parts = urlsplit(url)
    except ValueError:  # not even a URL (unbalanced brackets in the host, …)
        return False
    if not parts.scheme or not parts.netloc:
        return False
    try:
        httpx.head(url, timeout=timeout_s)
    except (httpx.HTTPError, httpx.InvalidURL):
        return False
    return True


def _cli_ready(binary: str, model: str | None) -> bool:
    """Both halves of the CLI backend present: the executable and the model file."""
    if not (os.path.isfile(binary) or shutil.which(binary)):
        return False
    return bool(model) and os.path.isfile(model or "")


def _on_ingest_requested(raw: str | None) -> bool:
    """``TRANSCRIBE_ON_INGEST`` as a status report reads it: never fatal.

    The startup path parses it strictly and refuses to boot on a value it
    cannot read, so a running server can only get here with a good one. A
    report must not lose the whole capability block over a typo anyway.
    """
    try:
        return parse_bool_env(raw, ON_INGEST_ENV)
    except ValueError:
        return False


def transcription_configured(env: Mapping[str, str] | None = None) -> bool:
    """Whether a transcription backend is configured, from configuration alone (no probe)."""
    get = _env_reader(env)
    if get("WHATSAPP_TRANSCRIPTION_PROVIDER") not in (None, "whisper_cpp"):
        try:
            load_config(env)
        except TranscriptionError:
            return False
        return True
    return bool(get("WHISPER_URL") or get("WHISPER_BIN"))


def describe_status(
    env: Mapping[str, str] | None = None,
    probe: Callable[[str], bool] = probe_server,
) -> dict[str, Any]:
    """Whether transcription is possible here, for ``bridge_status``.

    ``backend`` names the variable that configures it — ``"url"`` for
    ``WHISPER_URL``, ``"bin"`` for ``WHISPER_BIN`` (the same two backends
    ``transcribe_audio`` reports as ``server`` / ``cli`` once it has run one).
    ``reachable`` is a live check: the HTTP probe for the server backend, the
    presence of the binary and the model file for the CLI one, and None when
    nothing is configured. ``on_ingest`` says whether the background worker is
    actually working through the backlog, which needs a backend too — without
    one it refuses to start whatever the variable says.
    """
    get = _env_reader(env)
    if get("WHATSAPP_TRANSCRIPTION_PROVIDER") not in (None, "whisper_cpp"):
        try:
            config = load_config(env)
        except TranscriptionError:
            return {
                "configured": False,
                "backend": "openai_compatible",
                "reachable": False,
                "model": None,
                "on_ingest": False,
            }
        if config.probe_error:
            reachable, probe_result = None, "invalid_config"
        else:
            reachable, probe_result = probe_http_provider(config, get("WHATSAPP_TRANSCRIPTION_API_KEY"))
        activity = _transcription_activity(config)
        success = activity.get("last_success_at")
        if (
            reachable is False
            and probe_result != "unauthorized"
            and success
            and datetime.now(UTC) - success < timedelta(minutes=15)
        ):
            reachable = None
        return {
            "configured": True,
            "backend": config.backend,
            "provider": config.provider,
            "endpoint_host": urlsplit(config.url or "").hostname,
            "reachable": reachable,
            "probe": probe_result,
            **({"probe_error": config.probe_error} if config.probe_error else {}),
            "last_success_at": success.isoformat() if success else None,
            "last_failure_at": activity["last_failure_at"].isoformat() if "last_failure_at" in activity else None,
            "model": config.model,
            "on_ingest": _on_ingest_requested(get(ON_INGEST_ENV)),
        }
    url, binary, model = get("WHISPER_URL"), get("WHISPER_BIN"), get("WHISPER_MODEL")
    backend = "url" if url else ("bin" if binary else None)
    reachable: bool | None = None
    if backend == "url" and url:
        reachable = bool(probe(url))
    elif backend == "bin" and binary:
        reachable = _cli_ready(binary, model)
    return {
        "configured": backend is not None,
        "backend": backend,
        "reachable": reachable,
        "model": model,
        "on_ingest": backend is not None and _on_ingest_requested(get(ON_INGEST_ENV)),
    }


def convert_to_wav16k(input_file: str, output_file: str) -> str:
    """Transcode any audio (WhatsApp voice notes are Opus/OGG) to 16 kHz mono PCM WAV."""
    if not os.path.isfile(input_file):
        raise FileNotFoundError(f"Audio file not found: {input_file}")
    cmd = [
        "ffmpeg",
        "-hide_banner",
        "-loglevel",
        "error",
        "-i",
        input_file,
        "-map",
        "0:a:0",
        "-vn",
        "-ac",
        "1",
        "-ar",
        "16000",
        "-c:a",
        "pcm_s16le",
        "-y",
        output_file,
    ]
    timeout = ffmpeg_timeout_s()
    try:
        subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True, text=True, check=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        raise TranscriptionError(f"ffmpeg timed out after {timeout}s preparing {input_file}") from None
    except FileNotFoundError:
        # Missing ffmpeg breaks every file, not this one: an outage of the
        # pipeline, so the caller retries instead of parking the audio.
        raise BackendUnavailableError(
            "ffmpeg is required to prepare audio for whisper but was not found on PATH"
        ) from None
    except subprocess.CalledProcessError as exc:
        raise TranscriptionError(f"ffmpeg failed to convert {input_file}: {exc.stderr.strip()}") from None
    return output_file


def _clean_context_text(text: str) -> str:
    text = unicodedata.normalize("NFC", text[:CHAT_CONTEXT_MAX_MESSAGE_CHARS])
    text = text.replace("\u2019", "'").replace("\r\n", "\n").replace("\r", "\n")
    text = "".join(ch if ch in ("\n", "\t") or unicodedata.category(ch)[0] != "C" else " " for ch in text)
    return _NUMERIC_MENTION_RE.sub(" ", _EMAIL_OR_JID_RE.sub(" ", _URL_RE.sub(" ", text)))


def _normalize_term(word: str) -> str:
    return word[:-2] if len(word) > 3 and word.endswith(("'s", "'S")) else word


_I_CONTRACTIONS = frozenset({"i'm", "i'll", "i've", "i'd"})


def _is_standalone_term(word: str) -> bool:
    """Acronyms and mixed-case, alphanumeric or dotted technical names kept at any position."""
    if not (2 <= len(word) <= CHAT_CONTEXT_MAX_TERM_CHARS) or word.casefold() in _I_CONTRACTIONS:
        return False
    letters = [ch for ch in word if ch.isalpha()]
    if len(word) <= 12 and len(letters) >= 2 and all(ch.isupper() for ch in letters):
        return True
    return (any(ch.isupper() for ch in word[1:]) and any(ch.islower() for ch in word)) or (
        word[0].isupper() and (any(ch.isdigit() for ch in word) or "." in word)
    )


def _is_plain_title_word(word: str) -> bool:
    return (
        2 <= len(word) <= CHAT_CONTEXT_MAX_TERM_CHARS
        and word[0].isupper()
        and any(ch.islower() for ch in word[1:])
        and word.casefold() not in _I_CONTRACTIONS
        and not _is_standalone_term(word)
    )


def extract_chat_glossary(
    messages: Sequence[str],
    *,
    max_terms: int = CHAT_CONTEXT_MAX_TERMS,
    max_chars: int = CHAT_CONTEXT_MAX_CHARS,
) -> str:
    """Extract a short, bounded glossary of likely proper names and acronyms."""
    if max_terms <= 0 or max_chars <= 0:
        return ""
    terms: list[str] = []
    seen: set[str] = set()
    total_chars = 0

    def add_term(candidate: str) -> None:
        nonlocal total_chars
        term = candidate.strip()
        key = term.casefold()
        added = len(term) + (2 if terms else 0)
        if (
            not term
            or len(term) > CHAT_CONTEXT_MAX_TERM_CHARS
            or key in seen
            or len(terms) >= max_terms
            or total_chars + added > max_chars
        ):
            return
        seen.add(key)
        terms.append(term)
        total_chars += added

    for raw in messages:
        if len(terms) >= max_terms:
            break
        for sentence in _SENTENCE_SPLIT_RE.split(_clean_context_text(raw)):
            matches = list(_WORD_RE.finditer(sentence))
            if not matches:
                continue
            alpha = [m.group(0) for m in matches if any(ch.isalpha() for ch in m.group(0))]
            if len(alpha) >= 4 and sum(1 for tok in alpha if tok.isupper()) >= len(alpha) * 0.75:
                continue
            idx = 0
            while idx < len(matches) and len(terms) < max_terms:
                tok = _normalize_term(matches[idx].group(0))
                if idx > 0 and _is_plain_title_word(tok):
                    end = idx + 1
                    while end < len(matches) and not sentence[matches[end - 1].end() : matches[end].start()].strip():
                        if not _is_plain_title_word(_normalize_term(matches[end].group(0))):
                            break
                        end += 1
                    if end - idx >= 2:
                        if end - idx <= 3:
                            add_term(" ".join(_normalize_term(matches[p].group(0)) for p in range(idx, end)))
                        idx = end
                        continue
                if _is_standalone_term(tok) or (idx > 0 and _is_plain_title_word(tok)):
                    add_term(tok)
                idx += 1
    return ", ".join(terms)


def _redact_prompt(message: str, prompt: str | None) -> str:
    """Scrub chat glossary text, encoded variants and terms from backend error strings."""
    clean = unicodedata.normalize("NFC", (prompt or "").strip())
    if not clean or not message:
        return message
    message = _ANSI_ESCAPE_RE.sub("", unicodedata.normalize("NFC", message))
    parts = [part.strip() for part in clean.split(",") if part.strip()]
    words = [word for part in parts if " " in part for word in part.split() if len(word) >= 3]
    targets = sorted(dict.fromkeys([clean, *parts, *words]), key=len, reverse=True)
    for target in targets:
        encoded: list[str] = []
        for variant in dict.fromkeys((target, target.lower())):
            json_form = json.dumps(variant)[1:-1]
            if json_form != variant:
                encoded.append(r"(?:\s|\\[nrt])+".join(re.escape(piece) for piece in json_form.split()))
            for url_form in (quote(variant, safe=""), quote_plus(variant)):
                if url_form != variant:
                    encoded.append(re.escape(url_form))
        if "'" in target:
            repr_form = target.replace("'", r"\'")
            encoded.append(r"\s+".join(re.escape(piece) for piece in repr_form.split()))
        for pattern in dict.fromkeys(encoded):
            message = re.sub(pattern, "[redacted]", message, flags=re.IGNORECASE)
        body = r"\s+".join(re.escape(piece) for piece in target.split())
        prefix = r"(?<![^\W_])" if target[0].isalnum() else ""
        suffix = r"(?![^\W_])" if target[-1].isalnum() else ""
        message = re.sub(prefix + body + suffix, "[redacted]", message, flags=re.IGNORECASE)
    return message


def _transcribe_via_server(wav_path: str, config: WhisperConfig, language: str, prompt: str | None = None) -> str:
    data = {"response_format": "json", "temperature": "0.0"}
    if language and language != "auto":
        data["language"] = language
    clean_prompt = (prompt or "").strip()
    if clean_prompt:
        data["prompt"] = clean_prompt
    if not config.url:
        raise BackendUnavailableError("WHISPER_URL is not set")
    try:
        with open(wav_path, "rb") as fh:
            response = httpx.post(
                config.url,
                files={"file": (os.path.basename(wav_path), fh, "audio/wav")},
                data=data,
                timeout=config.timeout_s,
            )
    # The server had the request and ran out of time on it: that is this file
    # (a long voice note, a slow model), the same way whisper-cli timing out is,
    # so it is parked rather than retried for WHISPER_TIMEOUT_S every round.
    except (httpx.ReadTimeout, httpx.WriteTimeout) as exc:
        raise TranscriptionError(f"whisper server timed out on this file after {config.timeout_s}s: {exc}") from None
    # Refused, reset, connect-timed-out, DNS, a URL httpx will not even build (a
    # port that is not a number): the server never answered about this file.
    # InvalidURL is not an HTTPError, which is why probe_server names it too.
    except (httpx.HTTPError, httpx.InvalidURL) as exc:
        raise BackendUnavailableError(f"whisper server request failed: {exc}") from None
    if response.status_code in OUTAGE_STATUSES:
        detail = _redact_prompt(response.text, clean_prompt)[:300]
        raise BackendUnavailableError(f"whisper server returned HTTP {response.status_code}: {detail}")
    if response.status_code != 200:
        detail = _redact_prompt(response.text, clean_prompt)[:300]
        raise TranscriptionError(f"whisper server returned HTTP {response.status_code}: {detail}")
    try:
        payload = response.json()
    except (json.JSONDecodeError, ValueError):
        # Some builds answer text/plain for response_format=text; accept that too.
        return response.text.strip()
    if isinstance(payload, dict) and "error" in payload:
        raise TranscriptionError(f"whisper server error: {_redact_prompt(str(payload['error']), clean_prompt)}")
    text = payload.get("text") if isinstance(payload, dict) else None
    if text is None:
        detail = _redact_prompt(str(payload), clean_prompt)[:300]
        raise TranscriptionError(f"whisper server returned no text: {detail}")
    return str(text).strip()


def _transcribe_via_cli(wav_path: str, config: WhisperConfig, language: str, prompt: str | None = None) -> str:
    # Half a CLI backend (no model, no binary) is a broken deployment, not a
    # file this machine cannot read: BackendUnavailableError, so nothing is parked.
    if not config.model:
        raise BackendUnavailableError("WHISPER_MODEL must point to a ggml model file when using WHISPER_BIN")
    if not config.model or not os.path.isfile(config.model):
        raise BackendUnavailableError(f"WHISPER_MODEL not found: {config.model}")
    binary = config.binary or ""
    if not binary or not (os.path.isfile(binary) or shutil.which(binary)):
        raise BackendUnavailableError(f"WHISPER_BIN not found or not executable: {binary}")

    out_prefix = os.path.splitext(wav_path)[0]
    cmd = [binary, "-m", config.model, "-f", wav_path, "-otxt", "-of", out_prefix, "-np", "-nt"]
    if language and language != "auto":
        cmd += ["-l", language]
    clean_prompt = (prompt or "").strip()
    if clean_prompt:
        cmd += ["--prompt", clean_prompt]
    try:
        subprocess.run(
            cmd, stdin=subprocess.DEVNULL, capture_output=True, text=True, check=True, timeout=config.timeout_s
        )
    except subprocess.TimeoutExpired:
        raise TranscriptionError(f"whisper-cli timed out after {config.timeout_s}s") from None
    except subprocess.CalledProcessError as exc:
        stderr = _redact_prompt((exc.stderr or "").strip(), clean_prompt)[:500]
        raise TranscriptionError(f"whisper-cli failed (exit {exc.returncode}): {stderr}") from None

    txt_path = out_prefix + ".txt"
    try:
        with open(txt_path, encoding="utf-8") as fh:
            return fh.read().strip()
    except FileNotFoundError:
        raise TranscriptionError(f"whisper-cli produced no transcript at {txt_path}") from None
    finally:
        if os.path.exists(txt_path):
            os.unlink(txt_path)


def probe_http_provider(config: WhisperConfig, key: str | None = None) -> tuple[bool | None, str]:
    """Authenticated HEAD only; no audio or ambient credentials are sent."""
    if config.probe_error:
        return None, "invalid_config"
    headers = {"Authorization": f"Bearer {key}"} if key else {}

    async def probe() -> tuple[bool, str]:
        async with httpx.AsyncClient(trust_env=False, follow_redirects=False, timeout=config.probe_timeout_s) as client:
            async with client.stream("HEAD", config.url or "", headers=headers) as response:
                if response.status_code in (401, 403):
                    return False, "unauthorized"
                return (
                    response.status_code not in (401, 403, 408, 429)
                    and response.status_code < 500
                    and not 300 <= response.status_code < 400,
                    "http_response",
                )

    for attempt in range(2):
        try:
            return asyncio.run(asyncio.wait_for(probe(), timeout=config.probe_timeout_s))
        except (httpx.TimeoutException, TimeoutError):
            return None, "timeout"
        except (httpx.NetworkError, httpx.RemoteProtocolError):
            result = (False, "unreachable")
        except (httpx.HTTPError, httpx.InvalidURL, ValueError):
            return False, "unreachable"
        if attempt:
            return result
    raise AssertionError("unreachable")


def _transcription_activity(config: WhisperConfig, outcome: str | None = None) -> dict[str, datetime]:
    """Process-local actual attempts, scoped to the configured provider/endpoint/model."""
    identity = (config.provider, config.url or config.binary, config.model)
    with _activity_lock:
        if outcome:
            _activity.setdefault(identity, {})[outcome] = datetime.now(UTC)
            _activity.move_to_end(identity)
            if len(_activity) > 32:
                _activity.popitem(last=False)
        return dict(_activity.get(identity, {}))


def confine_audio_path(source: str) -> str:
    """Explicit tool paths resolve inside the archive or configured media roots."""
    import whatsapp
    from errors import ToolError
    from media_upload import configured_media_root

    try:
        path = Path(source).expanduser()
        if not path.is_absolute():
            raise ValueError
        path = path.resolve()
        raw = os.getenv("WHATSAPP_MEDIA_ROOTS", "")
        roots = [Path(whatsapp.MESSAGES_DB_PATH).resolve().parent]
        roots.extend(Path(p.strip()).expanduser().resolve() for p in raw.split(os.pathsep) if p.strip())
        if not raw.strip():
            roots.append(Path(configured_media_root()).resolve())
        if not any(path.is_relative_to(root) for root in roots):
            raise ValueError
    except (OSError, RuntimeError, ValueError):
        raise ToolError("denied", "Audio file_path must stay inside the store or configured media roots") from None
    return str(path)


def _remaining(deadline: float) -> float:
    seconds = deadline - time.monotonic()
    if seconds <= 0:
        raise BackendUnavailableError("HTTP transcription exceeded whole-file deadline")
    return seconds


def _freeze_http_audio(source: str, work_dir: str, deadline: float) -> str:
    from private_files import private_makedirs, private_open

    directory = Path(work_dir) / "original"
    private_makedirs(str(directory))
    frozen = directory / Path(source).name
    _remaining(deadline)
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_BINARY", 0)
    try:
        with os.fdopen(os.open(source, flags), "rb") as original, private_open(str(frozen), "xb") as target:
            info = os.fstat(original.fileno())
            if not stat.S_ISREG(info.st_mode):
                raise TranscriptionError("HTTP transcription input must be a regular file")
            if info.st_size > MAX_HTTP_AUDIO_BYTES:
                raise TranscriptionError("HTTP transcription input exceeds 256 MiB")
            copied = 0
            while True:
                _remaining(deadline)
                block = original.read(1024 * 1024)
                if not block:
                    break
                copied += len(block)
                if copied > MAX_HTTP_AUDIO_BYTES:
                    raise TranscriptionError("HTTP transcription input exceeds 256 MiB")
                target.write(block)
        _remaining(deadline)
        return str(frozen)
    except FileNotFoundError:
        raise  # A purge is not a backend outage or a permanent transcription refusal.
    except OSError:
        raise TranscriptionError("HTTP transcription could not snapshot this audio") from None


def _http_parts(source: str, work_dir: str, deadline: float) -> tuple[list[Path], float]:
    path = Path(source)
    size = path.stat().st_size
    if size > MAX_HTTP_AUDIO_BYTES:
        raise TranscriptionError("HTTP transcription input exceeds 256 MiB")
    # Probe and encode the exact same private, bounded bytes even if the
    # caller replaces/appends to its file while this request is running.
    source = _freeze_http_audio(source, work_dir, deadline)
    try:
        # Restrict demuxers/protocols: playlists cannot fetch other local files
        # or remote URLs. Probe with the already packaged ffmpeg, no ffprobe.
        input_args = [
            "-protocol_whitelist",
            "file,pipe",
            "-format_whitelist",
            "ogg,wav,mp3,flac,aac,mov,matroska,amr,aiff,au",
            "-i",
            source,
        ]
        from transcription_usage import audio_duration

        seconds = audio_duration(source, deadline)
        # 32 kbit/s mono, ten-minute parts: far below 25 MB, in chronological order.
        subprocess.run(
            [
                "ffmpeg",
                "-nostdin",
                "-hide_banner",
                "-loglevel",
                "error",
                *input_args,
                "-map",
                "0:a:0",
                "-map_metadata",
                "-1",
                "-map_chapters",
                "-1",
                "-vn",
                "-ac",
                "1",
                "-ar",
                "16000",
                "-af",
                "asetpts=N/SR/TB",
                "-c:a",
                "libopus",
                "-b:a",
                "32k",
                "-f",
                "segment",
                "-segment_time",
                "600",
                "-reset_timestamps",
                "1",
                "-y",
                str(Path(work_dir) / "part-%04d.ogg"),
            ],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            check=True,
            timeout=min(_remaining(deadline), max(ffmpeg_timeout_s(), 10 + seconds / 10)),
        )
    except FileNotFoundError:
        raise BackendUnavailableError("HTTP transcription requires ffmpeg") from None
    except subprocess.TimeoutExpired:
        _remaining(deadline)
        raise TranscriptionError("HTTP transcription audio preparation exceeded its duration-scaled limit") from None
    except (subprocess.CalledProcessError, ValueError):
        raise TranscriptionError("HTTP transcription could not prepare this audio") from None
    parts = sorted(Path(work_dir).glob("part-*.ogg"))
    if not parts or len(parts) > 145 or any(p.stat().st_size > HTTP_UPLOAD_LIMIT for p in parts):
        raise TranscriptionError("HTTP transcription chunk exceeds upload limits")
    return parts, seconds


def _transcribe_http(source: Path, config: WhisperConfig, language: str) -> str:
    # Both callers are synchronous (the MCP SDK runs sync tools in a worker).
    # Cancellation closes the socket even while headers/upload are trickling.
    async def bounded() -> str:
        try:
            return await asyncio.wait_for(_transcribe_http_request(source, config, language), config.timeout_s)
        except TimeoutError:
            _transcription_activity(config, "last_failure_at")
            raise BackendUnavailableError("HTTP transcription backend exceeded request deadline") from None

    return asyncio.run(bounded())


async def _transcribe_http_request(source: Path, config: WhisperConfig, language: str) -> str:
    data = {"model": config.model or "", "response_format": "json"}
    if language and language != "auto":
        data["language"] = language
    key = os.getenv("WHATSAPP_TRANSCRIPTION_API_KEY", "").strip()
    headers = {"Accept-Encoding": "identity"}
    if key:
        headers["Authorization"] = f"Bearer {key}"
    try:
        async with httpx.AsyncClient(
            trust_env=False,
            follow_redirects=False,
            timeout=httpx.Timeout(config.timeout_s, connect=min(10, config.timeout_s)),
        ) as client:
            with source.open("rb") as audio:
                async with client.stream(
                    "POST",
                    config.url or "",
                    headers=headers,
                    files={"file": (source.name, audio, "audio/ogg")},
                    data=data,
                ) as response:
                    status = response.status_code
                    if status in (401, 403, 404, 405, 408, 429) or status >= 500 or 300 <= status < 400:
                        raise BackendUnavailableError(f"HTTP transcription backend returned HTTP {status}")
                    if not 200 <= status < 300:
                        raise TranscriptionError(f"HTTP transcription backend rejected this file (HTTP {status})")
                    if response.headers.get("Content-Encoding", "identity").strip().lower() != "identity":
                        raise BackendUnavailableError("HTTP transcription backend encoded response refused")
                    body = bytearray()
                    async for chunk in response.aiter_raw():
                        if len(body) + len(chunk) > HTTP_RESPONSE_LIMIT:
                            raise BackendUnavailableError("HTTP transcription backend response exceeds limits")
                        body.extend(chunk)
                    payload = json.loads(body)
    except TranscriptionError:
        _transcription_activity(config, "last_failure_at")
        raise
    except httpx.HTTPError:
        _transcription_activity(config, "last_failure_at")
        raise BackendUnavailableError("HTTP transcription backend request failed") from None
    except httpx.InvalidURL:
        raise BackendUnavailableError("HTTP transcription backend request failed") from None
    except (ValueError, RecursionError):
        _transcription_activity(config, "last_failure_at")
        raise TranscriptionError("HTTP transcription backend returned invalid JSON") from None
    text = payload.get("text") if isinstance(payload, dict) else None
    if not isinstance(text, str) or not text.strip():
        _transcription_activity(config, "last_failure_at")
        raise TranscriptionError("HTTP transcription backend returned no non-empty text field")
    return text.strip()


def transcribe_file(
    audio_path: str,
    language: str | None = None,
    config: WhisperConfig | None = None,
    *,
    source: str = "tool",
    prompt: str | None = None,
) -> dict:
    config = config or load_config()
    result = _metered_transcribe_file(audio_path, language, config, source=source, prompt=prompt)
    _transcription_activity(config, "last_success_at")
    return result


def _metered_transcribe_file(
    audio_path: str,
    language: str | None = None,
    config: WhisperConfig | None = None,
    *,
    source: str = "tool",
    prompt: str | None = None,
) -> dict:
    from transcription_usage import admission

    config = config or load_config()
    if config.backend is None:
        raise BackendUnavailableError(describe_setup_help())
    if config.provider == "openai_compatible":
        return _transcribe_file(audio_path, language, config, source=source)
    model = os.path.basename(config.model or "") or "unknown"
    with tempfile.TemporaryDirectory(prefix="wa-meter-transcribe-") as tmp:
        prepared = convert_to_wav16k(audio_path, os.path.join(tmp, "audio.wav"))
        with wave.open(prepared, "rb") as audio:
            duration = audio.getnframes() / audio.getframerate()
        if duration <= 0:
            raise TranscriptionError("Audio contains no decoded samples")
        with admission(duration, config.provider, model, source):
            result = _transcribe_wav(prepared, config, (language or "").strip() or config.language, prompt=prompt)
            if not isinstance(result.get("text"), str) or not result["text"].strip():
                raise TranscriptionError("Whisper backend returned no non-empty transcript")
    return {**result, "duration_s": duration, "provider": config.provider, "model": model}


def _transcribe_file(
    audio_path: str,
    language: str | None = None,
    config: WhisperConfig | None = None,
    *,
    source: str = "tool",
    prompt: str | None = None,
) -> dict:
    """Transcribe an audio file with the configured whisper backend.

    Returns ``{"text", "language", "backend"}``. Raises TranscriptionError when the
    backend refuses this file, BackendUnavailableError (a TranscriptionError) when there
    is no reachable backend at all, FileNotFoundError for a missing input file.
    """
    config = config or load_config()
    backend = config.backend
    if backend is None:
        raise BackendUnavailableError(describe_setup_help())
    lang = (language or "").strip() or config.language

    if backend == "openai_compatible":
        deadline = time.monotonic() + config.timeout_s
        with tempfile.TemporaryDirectory(prefix="wa-http-transcribe-") as tmp:
            parts, duration = _http_parts(audio_path, tmp, deadline)
            from transcription_usage import admission

            with admission(duration, config.provider, config.model or "", source, deadline=deadline):
                text = " ".join(
                    _transcribe_http(part, replace(config, timeout_s=_remaining(deadline)), lang) for part in parts
                )
        return {
            "text": text,
            "language": lang,
            "backend": backend,
            "provider": config.provider,
            "model": config.model,
            "duration_s": duration,
        }

    with tempfile.TemporaryDirectory(prefix="wa-whisper-") as tmp:
        wav_path = convert_to_wav16k(audio_path, os.path.join(tmp, "audio.wav"))
        return _transcribe_wav(wav_path, config, lang, prompt=prompt)


def _transcribe_wav(wav_path: str, config: WhisperConfig, lang: str, prompt: str | None = None) -> dict:
    clean_prompt = (prompt or "").strip() or None
    try:
        if config.backend == "server":
            text = _transcribe_via_server(wav_path, config, lang, prompt=clean_prompt)
        else:
            text = _transcribe_via_cli(wav_path, config, lang, prompt=clean_prompt)
    except TranscriptionError as exc:
        if clean_prompt:
            raise type(exc)(_redact_prompt(str(exc), clean_prompt)) from None
        raise

    return {"text": text, "language": lang, "backend": config.backend}
