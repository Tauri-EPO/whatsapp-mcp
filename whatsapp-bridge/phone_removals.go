package main

import (
	"context"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
)

type phoneRemovalKey struct{ kind, chat, id string }
type ownRemovalEntry struct {
	created             time.Time
	expected, uncertain removalDeadlines
	sending, observed   bool
	observation         *phoneRemovalObservation
	aliases             []string
}

type removalDeadlines []time.Time

func (d removalDeadlines) add(deadline time.Time) removalDeadlines {
	if len(d) == ownRemovalEchoCap {
		d = d[1:]
	}
	return append(d, deadline)
}

func (d removalDeadlines) live(now time.Time) removalDeadlines {
	live := d[:0]
	for _, deadline := range d {
		if deadline.After(now) {
			live = append(live, deadline)
		}
	}
	return live
}

const ownRemovalTTL = 24 * time.Hour
const uncertainRemovalTTL = time.Hour
const ownRemovalCap = 512
const ownRemovalEchoCap = 8

func (d archiveDeps) sendDeletePatch(ctx context.Context, patch appstate.PatchInfo) error {
	if d.sendRemoval != nil {
		return d.sendRemoval(ctx, patch)
	}
	return d.send(ctx, patch)
}

// SDK SendAppState launches echo dispatch before returning. Reserve keys before
// the call, retaining them only for accepted/uncertain patches. No timer or
// goroutine is needed: every access expires entries and insertion enforces a cap.
func (b *Bridge) sendRemovalAppState(ctx context.Context, patch appstate.PatchInfo) error {
	return b.withAppStateWriter(ctx, func(ctx context.Context) error {
		// Resolve once per distinct wire chat, before reserving or sending any
		// patch. A lookup failure is a definite local refusal, never a send
		// whose echo could later be mistaken for a phone mutation.
		aliasesByChat := map[string][]types.JID{}
		var keys []phoneRemovalKey
		var aliasesForKeys [][]types.JID
		for _, mutation := range patch.Mutations {
			if len(mutation.Index) < 2 {
				continue
			}
			kind, id := "", ""
			switch mutation.Index[0] {
			case appstate.IndexDeleteChat:
				kind = "delete_chat"
			case appstate.IndexDeleteMessageForMe:
				if len(mutation.Index) < 3 {
					continue
				}
				kind, id = "delete_for_me", mutation.Index[2]
			default:
				continue
			}
			chat, err := types.ParseJID(mutation.Index[1])
			if err != nil || chat.IsEmpty() {
				continue
			}
			chat = chat.ToNonAD()
			aliases, found := aliasesByChat[chat.String()]
			if !found {
				aliases, err = phoneRemovalIdentities(ctx, b.currentClient(), chat)
				if err != nil {
					b.Log.Warnf("Own removal patch not sent: local alias lookup failed: %v", err)
					return appStateNotSentError{fmt.Errorf("resolve removal aliases: %w", err)}
				}
				aliasesByChat[chat.String()] = aliases
			}
			canonical := chat
			for _, alias := range aliases {
				if alias.Server == types.DefaultUserServer {
					canonical = alias
					break
				}
			}
			keys = append(keys, phoneRemovalKey{kind, canonical.String(), id})
			aliasesForKeys = append(aliasesForKeys, aliases)
		}
		for i, key := range keys {
			b.rememberOwnRemoval(key, time.Now(), true)
			b.ownRemovalMu.Lock()
			if entry, ok := b.ownRemovals[key]; ok {
				entry.aliases = nil
				for _, alias := range aliasesForKeys[i] {
					entry.aliases = append(entry.aliases, alias.String())
				}
				b.ownRemovals[key] = entry
			}
			b.ownRemovalMu.Unlock()
		}

		err := b.sendAppStateConnected(ctx, patch)
		for _, key := range keys {
			b.finishOwnRemoval(key, err)
		}
		return err
	})
}

func (b *Bridge) pruneOwnRemovals(now time.Time) {
	for k, entry := range b.ownRemovals {
		entry.expected = entry.expected.live(now)
		entry.uncertain = entry.uncertain.live(now)
		if len(entry.expected) == 0 && len(entry.uncertain) == 0 && !entry.sending {
			delete(b.ownRemovals, k)
		} else {
			b.ownRemovals[k] = entry
		}
	}
}

func (b *Bridge) clearOwnRemovals() {
	b.ownRemovalMu.Lock()
	defer b.ownRemovalMu.Unlock()
	b.ownRemovals = nil
}

func (b *Bridge) rememberOwnRemoval(key phoneRemovalKey, now time.Time, sending bool) {
	b.ownRemovalMu.Lock()
	defer b.ownRemovalMu.Unlock()
	b.pruneOwnRemovals(now)
	if b.ownRemovals == nil {
		b.ownRemovals = make(map[phoneRemovalKey]ownRemovalEntry)
	}
	entry, exists := b.ownRemovals[key]
	if !exists && len(b.ownRemovals) >= ownRemovalCap {
		var oldest phoneRemovalKey
		var oldestCreated time.Time
		for k, entry := range b.ownRemovals {
			if oldestCreated.IsZero() || entry.created.Before(oldestCreated) {
				oldest, oldestCreated = k, entry.created
			}
		}
		delete(b.ownRemovals, oldest)
	}
	if !exists {
		entry.created = now
	}
	entry.expected = entry.expected.add(now.Add(ownRemovalTTL))
	entry.sending, entry.observed = sending, false
	entry.observation = nil
	b.ownRemovals[key] = entry
}

func (b *Bridge) removalEcho(key phoneRemovalKey, now time.Time, replay bool, observations ...phoneRemovalObservation) bool {
	v := phoneRemovalObservation{}
	if len(observations) > 0 {
		v = observations[0]
	}
	uncertain := false
	suppress := func() bool {
		b.ownRemovalMu.Lock()
		defer b.ownRemovalMu.Unlock()
		b.pruneOwnRemovals(now)
		entry, found := b.ownRemovals[key]
		if !found {
			for candidate, e := range b.ownRemovals {
				if candidate.kind != key.kind || candidate.id != key.id {
					continue
				}
				for _, alias := range e.aliases {
					if alias == key.chat {
						key, entry, found = candidate, e, true
						break
					}
				}
				if found {
					break
				}
			}
		}
		if !found {
			return false
		}
		if replay {
			accepted := len(entry.expected) > 0 || entry.observed
			if entry.sending {
				if !entry.observed {
					entry.observation = &v
				}
				// Reconcile settled patches, retaining the current send's reservation.
				if !entry.observed && len(entry.expected) > 0 {
					entry.expected = entry.expected[len(entry.expected)-1:]
				} else {
					entry.expected = nil
				}
				entry.uncertain = nil
				b.ownRemovals[key] = entry
			} else {
				delete(b.ownRemovals, key)
			}
			return accepted
		}
		switch {
		case len(entry.expected) > 0:
			entry.expected = entry.expected[1:]
			if entry.sending && len(entry.expected) == 0 {
				entry.observed = true
				entry.observation = &v
			}
		case len(entry.uncertain) > 0:
			entry.uncertain = entry.uncertain[1:]
			uncertain = true
		default:
			return false
		}
		if len(entry.expected) == 0 && len(entry.uncertain) == 0 && !entry.sending {
			delete(b.ownRemovals, key)
		} else {
			b.ownRemovals[key] = entry
		}
		return true
	}()
	if uncertain {
		chat, _ := types.ParseJID(key.chat)
		b.logPhoneRemoval(key.kind, chat, key.id, "uncertain", v)
	}
	return suppress
}

func (b *Bridge) finishOwnRemoval(key phoneRemovalKey, sendErr error) {
	b.ownRemovalMu.Lock()
	b.pruneOwnRemovals(time.Now())
	entry, found := b.ownRemovals[key]
	if !found {
		b.ownRemovalMu.Unlock()
		return
	}
	observed := entry.observed
	observation := entry.observation
	entry.observation = nil
	if appStateAccepted(sendErr) {
		// An accepted idempotent retry supersedes the earlier unknown attempt.
		entry.uncertain = nil
	} else if !observed {
		if len(entry.expected) > 0 {
			entry.expected = entry.expected[:len(entry.expected)-1]
		}
		if !appStateDefinitelyNotApplied(sendErr) {
			entry.uncertain = entry.uncertain.add(time.Now().Add(uncertainRemovalTTL))
		}
	}
	entry.sending, entry.observed = false, false
	if len(entry.expected) == 0 && len(entry.uncertain) == 0 {
		delete(b.ownRemovals, key)
	} else {
		b.ownRemovals[key] = entry
	}
	b.ownRemovalMu.Unlock()
	// A conflicting phone mutation can arrive while a refused patch is sending.
	// Without confirmed acceptance, publish the deferred observation once: a
	// removal was observed even though its origin cannot be proved.
	if !appStateAccepted(sendErr) && (observed || (observation != nil && observation.fullSync)) {
		chat, _ := types.ParseJID(key.chat)
		origin := "phone"
		if !appStateDefinitelyNotApplied(sendErr) {
			origin = "uncertain"
		}
		if observation != nil {
			b.logPhoneRemoval(key.kind, chat, key.id, origin, *observation)
		} else {
			b.logPhoneRemoval(key.kind, chat, key.id, origin)
		}
	}
}

// Phone removals retain content and record the owner's observation separately
// from a peer revoke. Existing callers without event metadata still only log.
func (b *Bridge) recordPhoneRemoval(kind string, chat types.JID, id string, fullSync bool, details ...phoneRemovalObservation) {
	if chat.IsEmpty() {
		return
	}
	v := phoneRemovalObservation{}
	if len(details) > 0 {
		v = details[0]
	}
	v.kind, v.id, v.fullSync, v.wireChat = kind, id, fullSync, chat
	v.chat = chat.ToNonAD()
	// Metadata-free synthetic observations retain their historical log-only
	// behavior; real events resolve aliases only on the durable worker.
	if v.at.IsZero() {
		v.chat = resolveUserJID(b.currentClient(), chat, types.EmptyJID)
	}
	if b.removalEcho(phoneRemovalKey{kind, v.chat.String(), id}, time.Now(), fullSync, v) {
		if fullSync {
			if kind == "delete_for_me" {
				b.Log.Debugf("Phone removal replay: kind=%s chat=%s message_id=%s", kind, chat, id)
			} else {
				b.Log.Debugf("Phone removal replay: kind=%s chat=%s", kind, chat)
			}
		}
		return
	}
	b.logPhoneRemoval(kind, v.chat, id, "phone", v)
}

func (b *Bridge) logPhoneRemoval(kind string, chat types.JID, id, origin string, details ...phoneRemovalObservation) {
	v := phoneRemovalObservation{}
	if len(details) > 0 {
		v = details[0]
	}
	v.kind, v.chat, v.id, v.origin = kind, chat, id, origin
	if v.fullSync {
		if v.kind == "delete_for_me" {
			b.Log.Debugf("Phone removal replay: kind=%s chat=%s message_id=%s", v.kind, v.chat, v.id)
		} else {
			b.Log.Debugf("Phone removal replay: kind=%s chat=%s", v.kind, v.chat)
		}
	} else if kind == "delete_for_me" {
		b.Log.Debugf("Phone removal: kind=%s chat=%s message_id=%s origin=%s", kind, chat, id, origin)
	} else {
		b.Log.Infof("Phone removal: kind=%s chat=%s origin=%s", kind, chat, origin)
	}

	if b.metrics != nil && !v.fullSync {
		switch v.kind {
		case "delete_for_me":
			b.metrics.phoneDeleteForMe.Add(1)
		case "delete_chat":
			b.metrics.phoneDeleteChat.Add(1)
		case "clear_chat":
			b.metrics.phoneClearChat.Add(1)
		}
	}

	b.queuePhoneRemovalMark(v)
}

func (b *Bridge) queuePhoneRemovalMark(observations ...phoneRemovalObservation) {
	if b.Store == nil {
		return
	}
	var valid []phoneRemovalObservation
	for _, v := range observations {
		if v.at.IsZero() || (v.kind != "delete_for_me" && v.bound.IsZero()) {
			continue
		}
		if v.wireChat.IsEmpty() {
			v.wireChat = v.chat
		}
		valid = append(valid, v)
	}
	if len(valid) == 0 {
		return
	}
	if err := b.enqueuePhoneRemoval(valid...); err != nil {
		if b.metrics != nil {
			b.metrics.storeFailures.Add(int64(len(valid)))
		}
		counts := map[phoneRemovalKey]int{}
		for _, v := range valid {
			counts[phoneRemovalKey{kind: v.kind, chat: v.chat.String()}]++
			if v.kind == "delete_for_me" {
				b.Log.Debugf("Phone removal mark lost: kind=%s chat=%s message_id=%s", v.kind, v.chat, v.id)
			}
		}
		for key, count := range counts {
			b.Log.Errorf("Phone removal mark was not queued: kind=%s chat=%s count=%d: %v", key.kind, key.chat, count, err)
		}
		return
	}
	b.startPhoneRemovalWorker()
}
