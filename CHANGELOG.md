# Changelog

## [2.20.3](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.20.2...v2.20.3) (2026-12-18)


### Dependencies

* bump golang.org/x/text from 0.44.0 to 0.45.0 in /whatsapp-bridge in the gomod-version-updates group ([#953](https://github.com/Tauri-EPO/whatsapp-mcp/issues/953)) ([8b82ad2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8b82ad23eb9420187cabefa50e3dce3649253393))
* bump pypdf from 7.3.0 to 7.4.0 in /whatsapp-mcp-server in the pip-version-updates group ([#954](https://github.com/Tauri-EPO/whatsapp-mcp/issues/954)) ([4d11ab5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4d11ab5e34d1b840136c550231e6c64c90b25b69))

## [2.20.2](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.20.1...v2.20.2) (2026-12-17)


### Dependencies

* bump github.com/klauspost/compress from 1.19.2 to 1.20.2 in /whatsapp-bridge in the gomod-security-updates group across 1 directory ([#951](https://github.com/Tauri-EPO/whatsapp-mcp/issues/951)) ([dea5846](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dea5846d0dba64a8f07ceaf6f084e1869dacb981))
* bump pypdf from 7.2.0 to 7.3.0 in /whatsapp-mcp-server in the pip-version-updates group ([#948](https://github.com/Tauri-EPO/whatsapp-mcp/issues/948)) ([e9b818f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e9b818f7d4b182b77d75edb9c9d2dce1f2598c5e))
* bump the gomod-version-updates group in /whatsapp-bridge with 2 updates ([#947](https://github.com/Tauri-EPO/whatsapp-mcp/issues/947)) ([9cf1fd2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9cf1fd254b73af85a2c65d7bb6ef0edddd7dc113))

## [2.20.1](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.20.0...v2.20.1) (2026-12-15)


### Dependencies

* bump alpine from 3.24 to 3.25 in /whatsapp-bridge ([#946](https://github.com/Tauri-EPO/whatsapp-mcp/issues/946)) ([59721be](https://github.com/Tauri-EPO/whatsapp-mcp/commit/59721be26467ad5173865131c63a0a5ea97124b3))

## [2.20.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.19.0...v2.20.0) (2026-12-09)


### Features

* **bridge:** ingest phone call_log records into calls table ([#937](https://github.com/Tauri-EPO/whatsapp-mcp/issues/937)) ([2a63cc3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2a63cc38841c4e8139a0285c709a824454aeb3a3))
* extract and store interactive message options ([#938](https://github.com/Tauri-EPO/whatsapp-mcp/issues/938)) ([1f079b3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1f079b3c60bb273a08ebdd8ba2ef8fb54201debe))
* **mcp:** add list_calls tool for voice and video call history ([#939](https://github.com/Tauri-EPO/whatsapp-mcp/issues/939)) ([1cfcdbf](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1cfcdbfbb16efce95d15970ae2ab5638f35b3d45))
* **mcp:** add optional chat context glossary to local transcribe_audio ([#932](https://github.com/Tauri-EPO/whatsapp-mcp/issues/932)) ([a03b4a7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a03b4a73951ed8170ad9c0271a6f2ed6449d8074))
* **starred:** sync and toggle starred messages ([#942](https://github.com/Tauri-EPO/whatsapp-mcp/issues/942)) ([08e1fe4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/08e1fe4a1307ffe46ee825e9d6c6912403c6e1d5))
* sync phone chat archived, muted and marked-unread state ([#940](https://github.com/Tauri-EPO/whatsapp-mcp/issues/940)) ([4c1c362](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4c1c3629165ef3e660103c5e1fd07f6a681bc4d0))
* **webhook:** add 24h failure window, 5x auth cutoff, Retry-After and period fields ([#945](https://github.com/Tauri-EPO/whatsapp-mcp/issues/945)) ([fccced0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/fccced031fe9587d949724916c859c659dab1e86)), closes [#944](https://github.com/Tauri-EPO/whatsapp-mcp/issues/944)


### Bug fixes

* **bridge:** ignore stale Connected events when socket is closed ([#929](https://github.com/Tauri-EPO/whatsapp-mcp/issues/929)) ([42b28a8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/42b28a8a51554893b5680e1de02f5e25581d363d)), closes [#917](https://github.com/Tauri-EPO/whatsapp-mcp/issues/917)
* **bridge:** repair diverged app-state collection on 409 LTHash failure ([#936](https://github.com/Tauri-EPO/whatsapp-mcp/issues/936)) ([ce21214](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ce21214165b312e8bf1da45e23ea07165cb46040)), closes [#918](https://github.com/Tauri-EPO/whatsapp-mcp/issues/918)
* **bridge:** send typing indicator to contact LID as well as phone JID ([#927](https://github.com/Tauri-EPO/whatsapp-mcp/issues/927)) ([fe56b6b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/fe56b6b21c43553b657637d1350c3ba640e1600c)), closes [#916](https://github.com/Tauri-EPO/whatsapp-mcp/issues/916)
* **bridge:** store readable fallback for unparsed message types ([#935](https://github.com/Tauri-EPO/whatsapp-mcp/issues/935)) ([9491a1d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9491a1d3ccbdef591c0a5bf5e29190e09f72fce8))
* **mcp:** exit stdio server with os._exit on SIGTERM/SIGINT ([#926](https://github.com/Tauri-EPO/whatsapp-mcp/issues/926)) ([ed71018](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ed71018ecb00b7d3937bffae1f462a317a95d8cb))


### Dependencies

* bump whatsmeow to v0.0.0-20261208180039-2e604102efac ([#928](https://github.com/Tauri-EPO/whatsapp-mcp/issues/928)) ([74dcce0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/74dcce0105598ee7ce27ab7280e9c3ab21f99de0)), closes [#914](https://github.com/Tauri-EPO/whatsapp-mcp/issues/914)

## [2.19.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.18.1...v2.19.0) (2026-12-06)


### Features

* coverage names every conversation with removed messages ([#907](https://github.com/Tauri-EPO/whatsapp-mcp/issues/907)) ([2d0102e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2d0102eca09fcf62dac8c0533d455004b889958a)), closes [#905](https://github.com/Tauri-EPO/whatsapp-mcp/issues/905)
* messages the owner deleted on the phone are marked in the archive ([#908](https://github.com/Tauri-EPO/whatsapp-mcp/issues/908)) ([7381925](https://github.com/Tauri-EPO/whatsapp-mcp/commit/738192513e640e401b831301ea703c8fac485f33)), closes [#906](https://github.com/Tauri-EPO/whatsapp-mcp/issues/906)


### Bug fixes

* an undecryptable delivery leaves a trace, a log line and a metric ([#897](https://github.com/Tauri-EPO/whatsapp-mcp/issues/897)) ([047695f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/047695f75f6d8fdd4d8d366b0f715170e55878a8)), closes [#888](https://github.com/Tauri-EPO/whatsapp-mcp/issues/888)
* cached media of a migrated LID chat moves to the phone chat's directory at startup ([#904](https://github.com/Tauri-EPO/whatsapp-mcp/issues/904)) ([92456b6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/92456b6e0a9743c329ab8f6e326eae429f297170)), closes [#899](https://github.com/Tauri-EPO/whatsapp-mcp/issues/899)
* LID chat migration merges colliding rows and refuses a changed mapping ([#895](https://github.com/Tauri-EPO/whatsapp-mcp/issues/895)) ([53c03a9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/53c03a9dcb3b4272dec5f96bd52ec90141376167)), closes [#888](https://github.com/Tauri-EPO/whatsapp-mcp/issues/888)
* LID chat migration moves polls and votes with their messages and guards a reassigned number ([#903](https://github.com/Tauri-EPO/whatsapp-mcp/issues/903)) ([57bbb96](https://github.com/Tauri-EPO/whatsapp-mcp/commit/57bbb96d1f32966b1c0a2bbd7487d659448a3775)), closes [#899](https://github.com/Tauri-EPO/whatsapp-mcp/issues/899)
* local message removals leave an audit trail ([#896](https://github.com/Tauri-EPO/whatsapp-mcp/issues/896)) ([02c32a3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/02c32a3346e620ffaeba502fc1947d85849717ba)), closes [#888](https://github.com/Tauri-EPO/whatsapp-mcp/issues/888)

## [2.18.1](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.18.0...v2.18.1) (2026-12-05)


### Dependencies

* bump the pip-version-updates group in /whatsapp-mcp-server with 3 updates ([#889](https://github.com/Tauri-EPO/whatsapp-mcp/issues/889)) ([9f2dcd0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9f2dcd055a1caf32483909f8c48b32acf400ef1c))

## [2.18.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.17.0...v2.18.0) (2026-12-04)


### Features

* name senders and flag mentions of this account ([#893](https://github.com/Tauri-EPO/whatsapp-mcp/issues/893)) ([8ac70f8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8ac70f8b05a0f359616c7ed5b272be5415d418b9))

## [2.17.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.16.0...v2.17.0) (2026-12-02)


### Features

* list_disabled_tools says which tools the policy hides and why ([#886](https://github.com/Tauri-EPO/whatsapp-mcp/issues/886)) ([1362d41](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1362d41056ae2ea02f5244fc965d9cef55ebddf2))

## [2.16.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.15.0...v2.16.0) (2026-12-02)


### Features

* add send_poll for native WhatsApp polls ([#879](https://github.com/Tauri-EPO/whatsapp-mcp/issues/879)) ([0e81e16](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0e81e1699365a16ba4b7dcbdd453affa0505d522))
* show who a group mention names ([#880](https://github.com/Tauri-EPO/whatsapp-mcp/issues/880)) ([4af9c39](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4af9c39d5dd44e13e4c971d76c688d5126e180a0))


### Bug fixes

* preservar o texto completo de mensagens com várias linhas ([#878](https://github.com/Tauri-EPO/whatsapp-mcp/issues/878)) ([35e78e5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/35e78e521993e7f3ff07b87995f3069fd7e1b3df))


### Dependencies

* bump modernc.org/sqlite from 1.62.0 to 1.63.0 in /whatsapp-bridge in the gomod-version-updates group ([#873](https://github.com/Tauri-EPO/whatsapp-mcp/issues/873)) ([a909aac](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a909aac9c26e3875cff9373648c3e49d39bbe5bf))
* bump pypdf from 7.1.0 to 7.1.1 in /whatsapp-mcp-server in the pip-version-updates group ([#874](https://github.com/Tauri-EPO/whatsapp-mcp/issues/874)) ([538396a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/538396a6f9e1dabbbd94bbea699da3c3bc31692f))

## [2.15.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.14.2...v2.15.0) (2026-11-25)


### Features

* add get_profile for a live photo, about and verified name ([#869](https://github.com/Tauri-EPO/whatsapp-mcp/issues/869)) ([0fe7d46](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0fe7d46d424a0e69baa186e9abe1c4de07a68238))
* set the paired account's profile photo, about and push name ([#871](https://github.com/Tauri-EPO/whatsapp-mcp/issues/871)) ([5a621a5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5a621a5b1ad2b0e197bc74670e4b4040e86caf9b)), closes [#870](https://github.com/Tauri-EPO/whatsapp-mcp/issues/870)

## [2.14.2](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.14.1...v2.14.2) (2026-11-23)


### Bug fixes

* make repeated agent mistakes unwritable (LF Go files, canonical bound times, one-database test store) ([#860](https://github.com/Tauri-EPO/whatsapp-mcp/issues/860)) ([ef2e7e9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ef2e7e975e7318520e3a4b08415aa5d37ed3370c))

## [2.14.1](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.14.0...v2.14.1) (2026-11-21)


### Dependencies

* bump pypdf from 7.0.0 to 7.1.0 in /whatsapp-mcp-server in the pip-version-updates group ([#852](https://github.com/Tauri-EPO/whatsapp-mcp/issues/852)) ([cc905f6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cc905f6cb7c9bbccc3d40c8ff1a3711ba8799535))

## [2.14.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.13.0...v2.14.0) (2026-11-20)


### Features

* MCP annotations on every tool; split group invite link read and reset ([#854](https://github.com/Tauri-EPO/whatsapp-mcp/issues/854)) ([5b6bde0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5b6bde08cf85438b06479bf47d512d55325752a0))

## [2.13.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.12.0...v2.13.0) (2026-11-19)


### Features

* webhook-only chat allow-list on the runtime receiver (allowed_chats) ([#847](https://github.com/Tauri-EPO/whatsapp-mcp/issues/847)) ([2edc2a2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2edc2a2c24d3110a79a88314abc386527159a727)), closes [#846](https://github.com/Tauri-EPO/whatsapp-mcp/issues/846)

## [2.12.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.11.0...v2.12.0) (2026-11-18)


### Features

* runtime webhook in bridge_status, get_webhook and test_webhook ([#842](https://github.com/Tauri-EPO/whatsapp-mcp/issues/842)) ([2da0ea0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2da0ea07249db314cb27c0851213de22d6d03979)), closes [#833](https://github.com/Tauri-EPO/whatsapp-mcp/issues/833) [#834](https://github.com/Tauri-EPO/whatsapp-mcp/issues/834)


### Bug fixes

* mark list_messages context rows; report the runtime webhook at startup ([#841](https://github.com/Tauri-EPO/whatsapp-mcp/issues/841)) ([9727104](https://github.com/Tauri-EPO/whatsapp-mcp/commit/972710437d2e1bbd891764055551c600b0f23cce)), closes [#838](https://github.com/Tauri-EPO/whatsapp-mcp/issues/838) [#835](https://github.com/Tauri-EPO/whatsapp-mcp/issues/835)


### Dependencies

* bump the gomod-version-updates group in /whatsapp-bridge with 3 updates ([#836](https://github.com/Tauri-EPO/whatsapp-mcp/issues/836)) ([3bb1090](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3bb10906f1e692615ae8976d99ae51e3ac3569a6))
* bump the pip-version-updates group in /whatsapp-mcp-server with 2 updates ([#837](https://github.com/Tauri-EPO/whatsapp-mcp/issues/837)) ([0306f94](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0306f9434264c5ee19e9f01c2b2759356794f89a))

## [2.11.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.10.0...v2.11.0) (2026-11-12)


### Features

* add forwarding labels and quoted document sends ([#812](https://github.com/Tauri-EPO/whatsapp-mcp/issues/812)) ([bfa8765](https://github.com/Tauri-EPO/whatsapp-mcp/commit/bfa8765803856efbe0e15e7b643529ff2da81da0))
* add message receipts, group creation and business checks ([#818](https://github.com/Tauri-EPO/whatsapp-mcp/issues/818)) ([cfca7ec](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cfca7ec66288f2e9d50bd7cb5f4e558dabbb607a)), closes [#804](https://github.com/Tauri-EPO/whatsapp-mcp/issues/804) [#806](https://github.com/Tauri-EPO/whatsapp-mcp/issues/806) [#807](https://github.com/Tauri-EPO/whatsapp-mcp/issues/807)
* block_contact, get_blocklist and delete_chat through the bridge ([#810](https://github.com/Tauri-EPO/whatsapp-mcp/issues/810)) ([f649d64](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f649d6462672e0050afd89d9ecc903d2f0902816))
* bridge_status answers minimally by default; full payload behind detail=true ([#832](https://github.com/Tauri-EPO/whatsapp-mcp/issues/832)) ([aa0e684](https://github.com/Tauri-EPO/whatsapp-mcp/commit/aa0e6840ccfb63d0563cd92ad589a7ef1ef3e3c1))
* delete_messages_for_me ("Delete for me") through the bridge ([#817](https://github.com/Tauri-EPO/whatsapp-mcp/issues/817)) ([fed58b0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/fed58b03f43510968afc50fe7497dd64063b493d))
* search saved pre-edit message text ([#826](https://github.com/Tauri-EPO/whatsapp-mcp/issues/826)) ([499d419](https://github.com/Tauri-EPO/whatsapp-mcp/commit/499d41974c42699194ace19996c4cac540202c5c)), closes [#821](https://github.com/Tauri-EPO/whatsapp-mcp/issues/821)


### Bug fixes

* decrypt secret-encrypted edits and preserve original text ([#820](https://github.com/Tauri-EPO/whatsapp-mcp/issues/820)) ([88694b5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/88694b543123b0eafd5bbe364c8c792ffeb6b734)), closes [#801](https://github.com/Tauri-EPO/whatsapp-mcp/issues/801)
* legacy /api/delete uses the authorized canonical chat key ([#830](https://github.com/Tauri-EPO/whatsapp-mcp/issues/830)) ([412ad76](https://github.com/Tauri-EPO/whatsapp-mcp/commit/412ad767eae12b4121ccc471d223c566232b620b))
* retain receipts that precede their own originals ([#823](https://github.com/Tauri-EPO/whatsapp-mcp/issues/823)) ([8a392d3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8a392d3e390c11a1c5bf126ebb242ade5d436510)), closes [#814](https://github.com/Tauri-EPO/whatsapp-mcp/issues/814) [#824](https://github.com/Tauri-EPO/whatsapp-mcp/issues/824)


### Dependencies

* bump golang.org/x/net and take Debian fixes in the server image; readable Trivy reports, steadier Go gates ([#822](https://github.com/Tauri-EPO/whatsapp-mcp/issues/822)) ([8d7d338](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8d7d33823cbc16e789a523a997ff06368afebf1f))

## [2.10.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.9.4...v2.10.0) (2026-11-10)


### Features

* read_media puts a document's identity first and WHATSAPP_MEDIA_INLINE pins its shape ([#797](https://github.com/Tauri-EPO/whatsapp-mcp/issues/797)) ([9f00d19](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9f00d19c1bad87880fe87fc4d4feead456fec026))


### Dependencies

* bump modernc.org/sqlite from 1.61.0 to 1.61.1 in /whatsapp-bridge in the gomod-version-updates group ([#793](https://github.com/Tauri-EPO/whatsapp-mcp/issues/793)) ([c229052](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c2290521255e5ba4b4fe4dd77c61822f4392120b))
* bump pypdf from 6.21.3 to 6.21.4 in /whatsapp-mcp-server in the pip-security-updates group across 1 directory ([#792](https://github.com/Tauri-EPO/whatsapp-mcp/issues/792)) ([1e05db5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1e05db57587be4c7b9ba0da33bcc33f255633c1d))

## [2.9.4](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.9.3...v2.9.4) (2026-11-03)


### Bug fixes

* aceita authorization vazio no webhook de runtime ([#789](https://github.com/Tauri-EPO/whatsapp-mcp/issues/789)) ([224edf2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/224edf2d2ae5930df44335d4f0d59667a225a6c9))

## [2.9.3](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.9.2...v2.9.3) (2026-11-03)


### Bug fixes

* entrega do webhook de runtime envia Authorization quando há chave configurada ([#785](https://github.com/Tauri-EPO/whatsapp-mcp/issues/785)) ([d787aa7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d787aa7ed6848e2c99c44bf339f1135f9e052c40)), closes [#784](https://github.com/Tauri-EPO/whatsapp-mcp/issues/784)

## [2.9.2](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.9.1...v2.9.2) (2026-10-30)


### Bug fixes

* back off ingest checks, improve transcription probes and preserve reset intents ([#780](https://github.com/Tauri-EPO/whatsapp-mcp/issues/780)) ([69ff989](https://github.com/Tauri-EPO/whatsapp-mcp/commit/69ff989cc0f192290b4c72ee1262ddfb5188a723))
* declare charset=utf-8 on HTTP JSON and SSE responses ([#759](https://github.com/Tauri-EPO/whatsapp-mcp/issues/759)) ([ea02295](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ea0229546a98b74c1fec999fd6980c1062502ecb))
* keep MCP HTTP sessions for 24 h and use a TCP healthcheck ([#765](https://github.com/Tauri-EPO/whatsapp-mcp/issues/765)) ([42786b9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/42786b9d47066f22c0674fcf71af76059d0158c8)), closes [#757](https://github.com/Tauri-EPO/whatsapp-mcp/issues/757) [#754](https://github.com/Tauri-EPO/whatsapp-mcp/issues/754)
* smoke.sh checks its own checkout; confine its test fixtures' git discovery ([#782](https://github.com/Tauri-EPO/whatsapp-mcp/issues/782)) ([79228a3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/79228a3f778a60045238761dbc6d122960e2ccd0))
* transcribe sent voice notes only from the first start with them on ([#752](https://github.com/Tauri-EPO/whatsapp-mcp/issues/752)) ([ea3308e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ea3308eeab7f1b7bc2ef98d3eaafdf8e359f9021)), closes [#751](https://github.com/Tauri-EPO/whatsapp-mcp/issues/751)


### Dependencies

* bump certifi and opentelemetry-api in the MCP server lock ([#766](https://github.com/Tauri-EPO/whatsapp-mcp/issues/766)) ([0f93b8d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0f93b8dbd4d69011d09333712ed77f62d5d01b88))
* bump modernc.org/sqlite from 1.60.1 to 1.61.0 in /whatsapp-bridge in the gomod-version-updates group ([#760](https://github.com/Tauri-EPO/whatsapp-mcp/issues/760)) ([dfdd5b8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dfdd5b838bfe94367925ec0309b77e3f23057e6c))
* bump pypdf from 6.21.2 to 6.21.3 in /whatsapp-mcp-server in the pip-version-updates group ([#783](https://github.com/Tauri-EPO/whatsapp-mcp/issues/783)) ([2a78244](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2a7824402fd3ba688a7e73e2fe29435647bad5bc))

## [2.9.1](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.9.0...v2.9.1) (2026-10-21)


### Bug fixes

* stop asking every six hours about groups this account left ([#747](https://github.com/Tauri-EPO/whatsapp-mcp/issues/747)) ([ae204a9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ae204a907e3320626b69e0458e78f717a8028b13))
* stop repeating failed media retries against the owner's phone ([#744](https://github.com/Tauri-EPO/whatsapp-mcp/issues/744)) ([38ba30c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/38ba30cdde8a97804b093bc8b2cf0ffe00bdc95d))


### Dependencies

* bump pillow from 12.3.0 to 13.0.0 in /whatsapp-mcp-server in the pip-security-updates group across 1 directory ([#749](https://github.com/Tauri-EPO/whatsapp-mcp/issues/749)) ([3f3a6d6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3f3a6d66ca41feaed35701430ee8db495abbf0c8))
* bump the gomod-version-updates group in /whatsapp-bridge with 3 updates ([#740](https://github.com/Tauri-EPO/whatsapp-mcp/issues/740)) ([1a511f6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1a511f67d50f81534efa3d6ed1a749452135576b))
* bump the pip-version-updates group in /whatsapp-mcp-server with 2 updates ([#741](https://github.com/Tauri-EPO/whatsapp-mcp/issues/741)) ([f8fb806](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f8fb8069f78fd1da8297a65a325411729e0e4a1f))

## [2.9.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.8.0...v2.9.0) (2026-10-15)


### Features

* add Unix MCP and operator listeners alongside TCP ([#739](https://github.com/Tauri-EPO/whatsapp-mcp/issues/739)) ([e88abd8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e88abd8712ae02663d07655bb253531f3742ffe8)), closes [#705](https://github.com/Tauri-EPO/whatsapp-mcp/issues/705)
* measure MCP memory and add WhatsApp egress proxy ([#738](https://github.com/Tauri-EPO/whatsapp-mcp/issues/738)) ([f3853fd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f3853fd0031485537bd3d8b4cda534514b415d4c)), closes [#704](https://github.com/Tauri-EPO/whatsapp-mcp/issues/704) [#706](https://github.com/Tauri-EPO/whatsapp-mcp/issues/706)
* persist group settings and send WebP stickers ([#737](https://github.com/Tauri-EPO/whatsapp-mcp/issues/737)) ([097a96c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/097a96c86a4658843353b7b80262a9c4e7c63351)), closes [#714](https://github.com/Tauri-EPO/whatsapp-mcp/issues/714) [#715](https://github.com/Tauri-EPO/whatsapp-mcp/issues/715)
* transcribe sent audio and search original document filenames ([#731](https://github.com/Tauri-EPO/whatsapp-mcp/issues/731)) ([71897b9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/71897b98ebef183dc9a8bd72feaed8539e8ae503)), closes [#711](https://github.com/Tauri-EPO/whatsapp-mcp/issues/711) [#712](https://github.com/Tauri-EPO/whatsapp-mcp/issues/712)


### Bug fixes

* diagnose connect failures and deliver runtime storage warnings ([#732](https://github.com/Tauri-EPO/whatsapp-mcp/issues/732)) ([27815a0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/27815a01d96964c0b048a8965ffe7b6ea5b192d4)), closes [#718](https://github.com/Tauri-EPO/whatsapp-mcp/issues/718) [#716](https://github.com/Tauri-EPO/whatsapp-mcp/issues/716) [#726](https://github.com/Tauri-EPO/whatsapp-mcp/issues/726)


### Refactoring

* separate chat policy snapshots and local contact names ([#733](https://github.com/Tauri-EPO/whatsapp-mcp/issues/733)) ([8cbc04d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8cbc04de04e36fb0ba58b0f9e426ff226596c73e)), closes [#723](https://github.com/Tauri-EPO/whatsapp-mcp/issues/723) [#730](https://github.com/Tauri-EPO/whatsapp-mcp/issues/730)

## [2.8.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.7.0...v2.8.0) (2026-10-14)


### Features

* add private operator chat search ([#729](https://github.com/Tauri-EPO/whatsapp-mcp/issues/729)) ([a748e24](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a748e2444a7792281be2f5e376220d3e24b72ad6))
* add runtime connection webhooks and receiver filters ([#725](https://github.com/Tauri-EPO/whatsapp-mcp/issues/725)) ([1851b79](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1851b79cd39e24e6d8f22c4426090cc25d929ffa))

## [2.7.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.6.0...v2.7.0) (2026-10-14)


### Features

* allow runtime narrowing of the chat allow-list ([#722](https://github.com/Tauri-EPO/whatsapp-mcp/issues/722)) ([85e1abf](https://github.com/Tauri-EPO/whatsapp-mcp/commit/85e1abf960fe27d56833f61659316aed9514c8c7)), closes [#720](https://github.com/Tauri-EPO/whatsapp-mcp/issues/720)

## [2.6.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.5.1...v2.6.0) (2026-10-13)


### Features

* add runtime HMAC-signed message webhooks ([#708](https://github.com/Tauri-EPO/whatsapp-mcp/issues/708)) ([a35cca6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a35cca6452b8a87186d72af02be3fd6a9250986b)), closes [#707](https://github.com/Tauri-EPO/whatsapp-mcp/issues/707)


### Dependencies

* bump whatsmeow to v0.0.0-20261013142727-4cf8bc8e0aeb ([#717](https://github.com/Tauri-EPO/whatsapp-mcp/issues/717)) ([c62a1c1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c62a1c1551ba8ccad800150c77c3ad817aceeedc))

## [2.5.1](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.5.0...v2.5.1) (2026-10-13)


### Bug fixes

* prevent restart loops after WhatsApp device unlink ([#700](https://github.com/Tauri-EPO/whatsapp-mcp/issues/700)) ([b6abfc4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b6abfc4012926ec1ae2863d687a73200f606923b)), closes [#698](https://github.com/Tauri-EPO/whatsapp-mcp/issues/698)
* request history under allowed chat spellings ([#699](https://github.com/Tauri-EPO/whatsapp-mcp/issues/699)) ([3ec4e51](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3ec4e51ef53eb94793814359d0e6b7f10fad4952)), closes [#694](https://github.com/Tauri-EPO/whatsapp-mcp/issues/694)

## [2.5.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.4.0...v2.5.0) (2026-10-11)


### Features

* anchor history requests for media repair ([#697](https://github.com/Tauri-EPO/whatsapp-mcp/issues/697)) ([57d28fd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/57d28fd0eb6d5e0779f5d6de29cdd743534fe144))


### Bug fixes

* repair legacy media locators during history replay ([#695](https://github.com/Tauri-EPO/whatsapp-mcp/issues/695)) ([7e3cbcd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7e3cbcdefd9b1f2e51702a3eced18b0da717bfad)), closes [#452](https://github.com/Tauri-EPO/whatsapp-mcp/issues/452)

## [2.4.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.3.0...v2.4.0) (2026-10-11)


### Features

* add opt-in S3 media cache and verified migration ([#683](https://github.com/Tauri-EPO/whatsapp-mcp/issues/683)) ([ff9acd6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ff9acd66ddf0c44ae47273161378d17fc7adde42)), closes [#649](https://github.com/Tauri-EPO/whatsapp-mcp/issues/649) [#657](https://github.com/Tauri-EPO/whatsapp-mcp/issues/657) [#658](https://github.com/Tauri-EPO/whatsapp-mcp/issues/658)
* isolate MCP from the private operator network ([#680](https://github.com/Tauri-EPO/whatsapp-mcp/issues/680)) ([953abf7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/953abf715d90f651d20b95bb9d2ccd973e6a1ef6)), closes [#678](https://github.com/Tauri-EPO/whatsapp-mcp/issues/678)
* read original media as verified base64 chunks ([#687](https://github.com/Tauri-EPO/whatsapp-mcp/issues/687)) ([1934a7c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1934a7c0e3778de70168ce19971b4a413a0cb26a)), closes [#682](https://github.com/Tauri-EPO/whatsapp-mcp/issues/682)


### Bug fixes

* restore operator usage in split topology ([#686](https://github.com/Tauri-EPO/whatsapp-mcp/issues/686)) ([5825ed4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5825ed486d8d56d051a92ecaa5d90dcaa25f9e8e)), closes [#684](https://github.com/Tauri-EPO/whatsapp-mcp/issues/684)
* stop oversized ingest retries and partial spool downloads ([#693](https://github.com/Tauri-EPO/whatsapp-mcp/issues/693)) ([5fc86dc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5fc86dc204e71d17fcf637c20d555ab9a5d47476)), closes [#691](https://github.com/Tauri-EPO/whatsapp-mcp/issues/691) [#692](https://github.com/Tauri-EPO/whatsapp-mcp/issues/692)

## [2.3.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.2.0...v2.3.0) (2026-10-10)


### Features

* add local media operator controls and status cleanup ([#676](https://github.com/Tauri-EPO/whatsapp-mcp/issues/676)) ([db6b8d6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/db6b8d6b6b0f4e80add9ae13828b1ac6e37faadf)), closes [#650](https://github.com/Tauri-EPO/whatsapp-mcp/issues/650) [#657](https://github.com/Tauri-EPO/whatsapp-mcp/issues/657) [#658](https://github.com/Tauri-EPO/whatsapp-mcp/issues/658)
* add OAuth resource server and HTTP transcription provider ([#672](https://github.com/Tauri-EPO/whatsapp-mcp/issues/672)) ([7a48f6b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7a48f6bfb09842b940e3ca3d7a15b366f6f41799)), closes [#640](https://github.com/Tauri-EPO/whatsapp-mcp/issues/640) [#636](https://github.com/Tauri-EPO/whatsapp-mcp/issues/636)
* add opt-in shared proxy compose override ([#679](https://github.com/Tauri-EPO/whatsapp-mcp/issues/679)) ([1c1abb4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1c1abb4a1fef7062b9b9ffdbe75c7761325ece0e))
* add persistent send budgets and MCP token rotation ([#673](https://github.com/Tauri-EPO/whatsapp-mcp/issues/673)) ([4235338](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4235338172c65811ee5814a2fe3ad5b6bcda885e)), closes [#635](https://github.com/Tauri-EPO/whatsapp-mcp/issues/635) [#655](https://github.com/Tauri-EPO/whatsapp-mcp/issues/655) [#656](https://github.com/Tauri-EPO/whatsapp-mcp/issues/656) [#644](https://github.com/Tauri-EPO/whatsapp-mcp/issues/644)
* add runtime settings and operator logout ([#669](https://github.com/Tauri-EPO/whatsapp-mcp/issues/669)) ([d5eea52](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d5eea525362ed4b6f11f853c4120ba8690e60140)), closes [#644](https://github.com/Tauri-EPO/whatsapp-mcp/issues/644) [#638](https://github.com/Tauri-EPO/whatsapp-mcp/issues/638) [#643](https://github.com/Tauri-EPO/whatsapp-mcp/issues/643)
* bound history and add operator archives ([#674](https://github.com/Tauri-EPO/whatsapp-mcp/issues/674)) ([4893a0e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4893a0e104bbbdd3dad4ad371901a8a414381fbb)), closes [#645](https://github.com/Tauri-EPO/whatsapp-mcp/issues/645) [#659](https://github.com/Tauri-EPO/whatsapp-mcp/issues/659) [#660](https://github.com/Tauri-EPO/whatsapp-mcp/issues/660)
* meter transcription usage and enforce monthly ceilings ([#675](https://github.com/Tauri-EPO/whatsapp-mcp/issues/675)) ([e566030](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e56603058c036b0b3966831b9b7aaa6f120abaec))


### Bug fixes

* enforce chat allow-list for group participants and webhooks ([#667](https://github.com/Tauri-EPO/whatsapp-mcp/issues/667)) ([6ff501b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6ff501bb7205bfc6f56a33b7912b90258c23bb05)), closes [#611](https://github.com/Tauri-EPO/whatsapp-mcp/issues/611) [#628](https://github.com/Tauri-EPO/whatsapp-mcp/issues/628)
* retain inbound edits until their originals arrive ([#668](https://github.com/Tauri-EPO/whatsapp-mcp/issues/668)) ([dcd10d6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dcd10d667b2010baf6d61bdfdddc991414b42cbe)), closes [#666](https://github.com/Tauri-EPO/whatsapp-mcp/issues/666)


### Refactoring

* introduce cached media storage interface ([#681](https://github.com/Tauri-EPO/whatsapp-mcp/issues/681)) ([1b6d6bc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1b6d6bcfd307a5699509658f5d286c37f4295c8f))


### Dependencies

* bump golang.org/x/net to 0.60.0 ([#677](https://github.com/Tauri-EPO/whatsapp-mcp/issues/677)) ([089d006](https://github.com/Tauri-EPO/whatsapp-mcp/commit/089d0068c1a9a39f89276a73b3b7d664f8cae4e8))

## [2.2.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.1.0...v2.2.0) (2026-10-09)


### Features

* apply WhatsApp Business labels to chats ([#662](https://github.com/Tauri-EPO/whatsapp-mcp/issues/662)) ([078e77d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/078e77d31a9ede2e6380cdb8eeaa9f331ed65dde)), closes [#439](https://github.com/Tauri-EPO/whatsapp-mcp/issues/439)
* archive shared history, locations and reply metadata ([#651](https://github.com/Tauri-EPO/whatsapp-mcp/issues/651)) ([55d620a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/55d620a97170ef746c525e63ae387dca5a766d8d)), closes [#504](https://github.com/Tauri-EPO/whatsapp-mcp/issues/504) [#505](https://github.com/Tauri-EPO/whatsapp-mcp/issues/505) [#508](https://github.com/Tauri-EPO/whatsapp-mcp/issues/508) [#511](https://github.com/Tauri-EPO/whatsapp-mcp/issues/511) [#530](https://github.com/Tauri-EPO/whatsapp-mcp/issues/530) [#468](https://github.com/Tauri-EPO/whatsapp-mcp/issues/468) [#583](https://github.com/Tauri-EPO/whatsapp-mcp/issues/583) [#609](https://github.com/Tauri-EPO/whatsapp-mcp/issues/609)
* pair through a private operator listener ([#653](https://github.com/Tauri-EPO/whatsapp-mcp/issues/653)) ([ad15cf1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ad15cf14d37a1aeb5de223440a74d63355d24182))


### Bug fixes

* archive inbound edits and harden history and media recovery ([#664](https://github.com/Tauri-EPO/whatsapp-mcp/issues/664)) ([b6af7c5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b6af7c5c7cdf90d1abc5e982fab491267af517ef)), closes [#625](https://github.com/Tauri-EPO/whatsapp-mcp/issues/625) [#626](https://github.com/Tauri-EPO/whatsapp-mcp/issues/626) [#538](https://github.com/Tauri-EPO/whatsapp-mcp/issues/538) [#480](https://github.com/Tauri-EPO/whatsapp-mcp/issues/480) [#572](https://github.com/Tauri-EPO/whatsapp-mcp/issues/572)
* **bridge:** bound history transactions and retry archive writes ([#619](https://github.com/Tauri-EPO/whatsapp-mcp/issues/619)) ([36bea34](https://github.com/Tauri-EPO/whatsapp-mcp/commit/36bea34e1bd186ef21bd5a57dbb2010a0a5fed67)), closes [#565](https://github.com/Tauri-EPO/whatsapp-mcp/issues/565) [#607](https://github.com/Tauri-EPO/whatsapp-mcp/issues/607)
* **bridge:** preserve additional message kinds in the archive ([#608](https://github.com/Tauri-EPO/whatsapp-mcp/issues/608)) ([0ad5075](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0ad50757b71f52e28675d9ce65fc83debca26fd6)), closes [#507](https://github.com/Tauri-EPO/whatsapp-mcp/issues/507)
* **bridge:** require webhook opt-ins for channels and broadcasts ([#624](https://github.com/Tauri-EPO/whatsapp-mcp/issues/624)) ([1e81c26](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1e81c26e0f539e671c184f81a24fe494f0e21565)), closes [#577](https://github.com/Tauri-EPO/whatsapp-mcp/issues/577)
* **bridge:** resolve forwarded phone numbers before sending ([#615](https://github.com/Tauri-EPO/whatsapp-mcp/issues/615)) ([45e8d9f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/45e8d9f373b29a8067ab4ef5b4307045b5c8f7a5)), closes [#501](https://github.com/Tauri-EPO/whatsapp-mcp/issues/501)
* **bridge:** retry history and outbound persistence on busy stores ([#601](https://github.com/Tauri-EPO/whatsapp-mcp/issues/601)) ([6d59831](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6d59831659532d6bd3a30316ce94417244c7d8ac)), closes [#596](https://github.com/Tauri-EPO/whatsapp-mcp/issues/596)
* **bridge:** validate recipient identities and share JID resolution ([#620](https://github.com/Tauri-EPO/whatsapp-mcp/issues/620)) ([68ccb96](https://github.com/Tauri-EPO/whatsapp-mcp/commit/68ccb96920ab5f8c511ab17464db23cebbfb734f)), closes [#516](https://github.com/Tauri-EPO/whatsapp-mcp/issues/516) [#521](https://github.com/Tauri-EPO/whatsapp-mcp/issues/521)
* **bridge:** validate startup configuration before effects ([#598](https://github.com/Tauri-EPO/whatsapp-mcp/issues/598)) ([3488c7d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3488c7d95c4872b40f6aafa508ce64c20a97914f)), closes [#554](https://github.com/Tauri-EPO/whatsapp-mcp/issues/554)
* classify account restrictions and secure proxy rate limiting ([#652](https://github.com/Tauri-EPO/whatsapp-mcp/issues/652)) ([43a14e1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/43a14e1f1c2a539123b5be39c5a2c25feebc1a57))
* **mcp:** validate tool errors and log result shapes ([#630](https://github.com/Tauri-EPO/whatsapp-mcp/issues/630)) ([305fa7f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/305fa7fc612a4782513b258a17a43cc33824128f)), closes [#623](https://github.com/Tauri-EPO/whatsapp-mcp/issues/623)
* **media:** bound purge continuations and honor cached sizes ([#631](https://github.com/Tauri-EPO/whatsapp-mcp/issues/631)) ([4a477b4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4a477b4a0af905fdcad559eda8c0ed4eb29bdd6f)), closes [#509](https://github.com/Tauri-EPO/whatsapp-mcp/issues/509) [#510](https://github.com/Tauri-EPO/whatsapp-mcp/issues/510) [#616](https://github.com/Tauri-EPO/whatsapp-mcp/issues/616) [#586](https://github.com/Tauri-EPO/whatsapp-mcp/issues/586) [#600](https://github.com/Tauri-EPO/whatsapp-mcp/issues/600) [#606](https://github.com/Tauri-EPO/whatsapp-mcp/issues/606)
* **media:** distinguish undeclared lengths and enforce automatic byte limits ([#613](https://github.com/Tauri-EPO/whatsapp-mcp/issues/613)) ([ab09ed1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ab09ed1a355e2f5dad8fcffb4749d76ee0e5d248)), closes [#571](https://github.com/Tauri-EPO/whatsapp-mcp/issues/571)
* **media:** preserve outbox paths and private artifacts ([#654](https://github.com/Tauri-EPO/whatsapp-mcp/issues/654)) ([6d2a7b7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6d2a7b7f2dc69cf8e426c7194259c8ae6e1faa41)), closes [#597](https://github.com/Tauri-EPO/whatsapp-mcp/issues/597) [#548](https://github.com/Tauri-EPO/whatsapp-mcp/issues/548) [#555](https://github.com/Tauri-EPO/whatsapp-mcp/issues/555)
* **media:** preserve snapshots and captions across message replays ([#604](https://github.com/Tauri-EPO/whatsapp-mcp/issues/604)) ([e7323e3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e7323e3200668a9c62628d013012e886d8c3676b)), closes [#472](https://github.com/Tauri-EPO/whatsapp-mcp/issues/472)
* **media:** sniff MIME when forwarding cached images and videos ([#621](https://github.com/Tauri-EPO/whatsapp-mcp/issues/621)) ([7cac2a2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7cac2a2ff245cf4a42391208acdbec842d8ec9a6)), closes [#473](https://github.com/Tauri-EPO/whatsapp-mcp/issues/473)
* preserve media extraction and forwarding metadata ([#629](https://github.com/Tauri-EPO/whatsapp-mcp/issues/629)) ([b07fd1c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b07fd1c62dae3aa8edf4b02bf593e561e106400e)), closes [#622](https://github.com/Tauri-EPO/whatsapp-mcp/issues/622) [#537](https://github.com/Tauri-EPO/whatsapp-mcp/issues/537) [#535](https://github.com/Tauri-EPO/whatsapp-mcp/issues/535) [#536](https://github.com/Tauri-EPO/whatsapp-mcp/issues/536)
* **security:** the allow-list refuses a JID with more than one '@' ([#603](https://github.com/Tauri-EPO/whatsapp-mcp/issues/603)) ([4958688](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4958688a66b3cb265153763c60f746a626d46cd3)), closes [#602](https://github.com/Tauri-EPO/whatsapp-mcp/issues/602)
* strengthen archive storage, diagnostics and build gates ([#663](https://github.com/Tauri-EPO/whatsapp-mcp/issues/663)) ([a30bb30](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a30bb30329847afcfe4939b3bf07df7d77470a97)), closes [#556](https://github.com/Tauri-EPO/whatsapp-mcp/issues/556) [#568](https://github.com/Tauri-EPO/whatsapp-mcp/issues/568) [#553](https://github.com/Tauri-EPO/whatsapp-mcp/issues/553) [#582](https://github.com/Tauri-EPO/whatsapp-mcp/issues/582) [#566](https://github.com/Tauri-EPO/whatsapp-mcp/issues/566) [#573](https://github.com/Tauri-EPO/whatsapp-mcp/issues/573) [#546](https://github.com/Tauri-EPO/whatsapp-mcp/issues/546)
* unify Brazilian archive identities and refresh contact names ([#648](https://github.com/Tauri-EPO/whatsapp-mcp/issues/648)) ([2606d0c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2606d0cc58c933d668e3de0f9bb8304b536d8b30)), closes [#477](https://github.com/Tauri-EPO/whatsapp-mcp/issues/477) [#525](https://github.com/Tauri-EPO/whatsapp-mcp/issues/525) [#479](https://github.com/Tauri-EPO/whatsapp-mcp/issues/479) [#506](https://github.com/Tauri-EPO/whatsapp-mcp/issues/506)


### Refactoring

* **bridge:** cache recipient lookups and verify full sends ([#627](https://github.com/Tauri-EPO/whatsapp-mcp/issues/627)) ([c60c500](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c60c50005c7691ff8aa03588450395c04e27d573)), closes [#515](https://github.com/Tauri-EPO/whatsapp-mcp/issues/515) [#478](https://github.com/Tauri-EPO/whatsapp-mcp/issues/478)

## [2.1.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v2.0.0...v2.1.0) (2026-10-08)


### Features

* **bridge:** archive and unarchive a chat from the MCP (archive_chat) ([#587](https://github.com/Tauri-EPO/whatsapp-mcp/issues/587)) ([f8705c4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f8705c4fda386403e75c8223edd743aac9751009))
* **bridge:** log and count a group history bundle instead of dropping it silently ([#527](https://github.com/Tauri-EPO/whatsapp-mcp/issues/527)) ([5ac2ad7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5ac2ad7888eda9c6465215a3f8174163ed7bd93a)), closes [#468](https://github.com/Tauri-EPO/whatsapp-mcp/issues/468)
* **bridge:** status media is no longer downloaded automatically (WHATSAPP_MEDIA_AUTODOWNLOAD_STATUS) ([#467](https://github.com/Tauri-EPO/whatsapp-mcp/issues/467)) ([71b66d8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/71b66d8333824eb05fcaf0225952924552ec4ee6)), closes [#447](https://github.com/Tauri-EPO/whatsapp-mcp/issues/447)
* **mcp:** upload a file over HTTP and send it by upload_id ([#585](https://github.com/Tauri-EPO/whatsapp-mcp/issues/585)) ([1f55ef3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1f55ef390994b27b8293ab4acfa2505555c65c59)), closes [#441](https://github.com/Tauri-EPO/whatsapp-mcp/issues/441) [#605](https://github.com/Tauri-EPO/whatsapp-mcp/issues/605)


### Bug fixes

* accept lookup phone spellings in send tools ([#590](https://github.com/Tauri-EPO/whatsapp-mcp/issues/590)) ([3760277](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3760277535c5935c7fdc30f8a85ff64997f5bda2))
* **bridge:** a chat we start is never named after our own number ([#494](https://github.com/Tauri-EPO/whatsapp-mcp/issues/494)) ([9be088c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9be088cc0825a1236e4a1716b16ac8e1db51d6f4)), closes [#448](https://github.com/Tauri-EPO/whatsapp-mcp/issues/448)
* **bridge:** a file sent as a reply carries the quote ([#579](https://github.com/Tauri-EPO/whatsapp-mcp/issues/579)) ([0f42471](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0f42471ec1363ce605ba03cd11b5449838bffe1d)), closes [#476](https://github.com/Tauri-EPO/whatsapp-mcp/issues/476)
* **bridge:** a message that failed to store no longer triggers its media download ([#514](https://github.com/Tauri-EPO/whatsapp-mcp/issues/514)) ([bb06738](https://github.com/Tauri-EPO/whatsapp-mcp/commit/bb06738a3be8d45b31b96b8fec7b62409778480a)), closes [#454](https://github.com/Tauri-EPO/whatsapp-mcp/issues/454)
* **bridge:** a typo in a boolean switch stops the bridge instead of meaning the default ([#550](https://github.com/Tauri-EPO/whatsapp-mcp/issues/550)) ([e16ddcc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e16ddcc1832ee41f84e745a8016eeed3e0480de1)), closes [#483](https://github.com/Tauri-EPO/whatsapp-mcp/issues/483)
* **bridge:** a write that fails is retried on a busy database, counted, named in the log and flagged on the webhook ([#559](https://github.com/Tauri-EPO/whatsapp-mcp/issues/559)) ([a59fe91](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a59fe911b88125d23e02e360509e094af51d857f)), closes [#518](https://github.com/Tauri-EPO/whatsapp-mcp/issues/518) [#519](https://github.com/Tauri-EPO/whatsapp-mcp/issues/519) [#520](https://github.com/Tauri-EPO/whatsapp-mcp/issues/520) [#531](https://github.com/Tauri-EPO/whatsapp-mcp/issues/531)
* **bridge:** an empty file and a message with only a direct path are downloadable ([#564](https://github.com/Tauri-EPO/whatsapp-mcp/issues/564)) ([9f106ca](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9f106caf48a6be61a44eca69983d5a5a92841bb0)), closes [#474](https://github.com/Tauri-EPO/whatsapp-mcp/issues/474)
* **bridge:** bound the SQLite connection pools ([#569](https://github.com/Tauri-EPO/whatsapp-mcp/issues/569)) ([a427eb8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a427eb887a3d883b540ca89cd18fe8c845c079b2))
* **bridge:** download media by the message's own direct path, and do not call a fresh CDN refusal an expiry ([#541](https://github.com/Tauri-EPO/whatsapp-mcp/issues/541)) ([30b19fc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/30b19fc14509548f8ae6461568ea423ebb727bbd)), closes [#452](https://github.com/Tauri-EPO/whatsapp-mcp/issues/452)
* **bridge:** inbound media is written through the store root; a symlinked chat directory no longer receives files ([#481](https://github.com/Tauri-EPO/whatsapp-mcp/issues/481)) ([d7df049](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d7df0498eaac712e4aa3a31154ab647a66fb6c31)), closes [#453](https://github.com/Tauri-EPO/whatsapp-mcp/issues/453)
* **bridge:** keep the linked device from being logged out after a month (WHATSAPP_SESSION_KEEPALIVE_HOURS) ([#578](https://github.com/Tauri-EPO/whatsapp-mcp/issues/578)) ([6f81d21](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6f81d21ecbc3702dcc414aad9d57458d1f35c121))
* **bridge:** messages.db and whatsapp.db are created owner-only, and tightened at startup ([#549](https://github.com/Tauri-EPO/whatsapp-mcp/issues/549)) ([88fb5d1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/88fb5d15e2d6f1ef5fbafb596ef299a1537f39cb)), closes [#491](https://github.com/Tauri-EPO/whatsapp-mcp/issues/491)
* **bridge:** purge_media by criteria pages past the first 500 rows ([#488](https://github.com/Tauri-EPO/whatsapp-mcp/issues/488)) ([77844c2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/77844c202c2db49291661b666bba6c7f375c4383))
* **bridge:** refuse hours settings that cannot fit a duration ([#594](https://github.com/Tauri-EPO/whatsapp-mcp/issues/594)) ([82ed8cb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/82ed8cbc19eacefeb3e4f0dc73a5985fe4d5d3df))
* **bridge:** remember session keepalive across restarts ([#595](https://github.com/Tauri-EPO/whatsapp-mcp/issues/595)) ([fe15804](https://github.com/Tauri-EPO/whatsapp-mcp/commit/fe15804776f08f0891d8d08f84f18dc1180beb9b))
* **bridge:** resolve a recipient to the number WhatsApp has registered ([#503](https://github.com/Tauri-EPO/whatsapp-mcp/issues/503)) ([6d6ec43](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6d6ec431a8986e0c7bde7562163882c8ca1f3967)), closes [#444](https://github.com/Tauri-EPO/whatsapp-mcp/issues/444)
* **bridge:** shared locations are stored as text instead of dropped ([#464](https://github.com/Tauri-EPO/whatsapp-mcp/issues/464)) ([6c5246c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6c5246c756dbcf678d5683092f74f2442c1814e7))
* **bridge:** status updates stay off the webhook unless asked, and AUTODOWNLOAD=false stops the payload download ([#570](https://github.com/Tauri-EPO/whatsapp-mcp/issues/570)) ([73a388c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/73a388cec4c1cb687e679b23142adbad36d7cf9e)), closes [#482](https://github.com/Tauri-EPO/whatsapp-mcp/issues/482) [#484](https://github.com/Tauri-EPO/whatsapp-mcp/issues/484)
* **bridge:** store the CDN fields of media the bridge sends ([#456](https://github.com/Tauri-EPO/whatsapp-mcp/issues/456)) ([1e56490](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1e56490ef541aea23de2fd800fb0a4f65c2c69fe))
* **bridge:** the download, the purge and the webhook decide what is cached with one rule ([#581](https://github.com/Tauri-EPO/whatsapp-mcp/issues/581)) ([01b446e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/01b446e5039f03cd0448b996464bdf68d0e1bdce)), closes [#490](https://github.com/Tauri-EPO/whatsapp-mcp/issues/490)
* **bridge:** the startup line no longer states an FTS5 value it cannot know ([#539](https://github.com/Tauri-EPO/whatsapp-mcp/issues/539)) ([e36c3a2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e36c3a2f311fca7449daa3c9cb9fdef7a38d9b7c)), closes [#499](https://github.com/Tauri-EPO/whatsapp-mcp/issues/499)
* **bridge:** the text log format prints one line per message; control characters are escaped ([#563](https://github.com/Tauri-EPO/whatsapp-mcp/issues/563)) ([032d395](https://github.com/Tauri-EPO/whatsapp-mcp/commit/032d3959d0433f3d81cd76d20e8b02d2f5f7e282)), closes [#492](https://github.com/Tauri-EPO/whatsapp-mcp/issues/492)
* **bridge:** the webhook reads cached media through the store root ([#532](https://github.com/Tauri-EPO/whatsapp-mcp/issues/532)) ([ef2060d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ef2060d457c96d40b2672ac9959a331275f78d62)), closes [#493](https://github.com/Tauri-EPO/whatsapp-mcp/issues/493)
* **mcp:** a chat stored only under its LID is found by the contact's phone number ([#544](https://github.com/Tauri-EPO/whatsapp-mcp/issues/544)) ([cd74039](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cd740393a5a3d2a94c6b1963fdf11aa09e71c213))
* **mcp:** a HEIC is rendered from its primary image, never from an embedded thumbnail ([#500](https://github.com/Tauri-EPO/whatsapp-mcp/issues/500)) ([6b5d1f1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6b5d1f1338e313c8f455aedae3109de8a099e56a))
* **mcp:** an allow-listed number without a chat is not_found, not denied ([#560](https://github.com/Tauri-EPO/whatsapp-mcp/issues/560)) ([1fafdc0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1fafdc083020181a29bd37bcdf827a9e2e9327d5))
* **mcp:** as_text PDF errors never quote the parser; failure paths pinned ([#552](https://github.com/Tauri-EPO/whatsapp-mcp/issues/552)) ([08adf21](https://github.com/Tauri-EPO/whatsapp-mcp/commit/08adf21cfb2c89eb8d4e269d398d8860dea42edd))
* **mcp:** every contact tool finds a Brazilian number by either spelling ([#522](https://github.com/Tauri-EPO/whatsapp-mcp/issues/522)) ([0a899c0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0a899c0f346169cf37ed4a4b3c22efcd2e14d3bd)), closes [#475](https://github.com/Tauri-EPO/whatsapp-mcp/issues/475)
* **mcp:** find a Brazilian contact with or without the ninth digit ([#462](https://github.com/Tauri-EPO/whatsapp-mcp/issues/462)) ([0d1f567](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0d1f567b3150e951fd196911f51c6d22dd02bb38))
* **mcp:** messages.db and whatsapp.db are opened read-only; a wrong path is an error, not an empty database ([#529](https://github.com/Tauri-EPO/whatsapp-mcp/issues/529)) ([692fd8a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/692fd8a2ae8524e7cd203f59e13f3736548c8949))
* **mcp:** one unreadable page no longer fails a whole PDF in read_media(as_text=True) ([#513](https://github.com/Tauri-EPO/whatsapp-mcp/issues/513)) ([797ea13](https://github.com/Tauri-EPO/whatsapp-mcp/commit/797ea130fc7f6b98e12cb099572ecc5bf20fbb07))
* **media:** do not retry downloads refused for unsafe identities ([#593](https://github.com/Tauri-EPO/whatsapp-mcp/issues/593)) ([9baed1c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9baed1c9cb83a687550e4881e24caf72d20a12d5))
* **scripts:** upstream-harvest lists what changed since the mark, uncapped ([#512](https://github.com/Tauri-EPO/whatsapp-mcp/issues/512)) ([e9f843b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e9f843ba3fb09a1eab2f8a000fd2b6e7f6baea11)), closes [#455](https://github.com/Tauri-EPO/whatsapp-mcp/issues/455)


### Dependencies

* bump mcp to 2.3.0, pillow-heif to 1.8.0, pypdfium2 to 5.14.0 ([#463](https://github.com/Tauri-EPO/whatsapp-mcp/issues/463)) ([d7639df](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d7639dfc04f564c3fc54329e3291a1aa258114fe))
* bump modernc.org/sqlite to 1.59.0 ([#440](https://github.com/Tauri-EPO/whatsapp-mcp/issues/440)) ([6fa21ae](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6fa21ae7f51d643f26b8591da062e3ae55b357f7))
* bump modernc.org/sqlite to 1.60.1 ([#574](https://github.com/Tauri-EPO/whatsapp-mcp/issues/574)) ([b918a42](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b918a42017742fc97b2a9636652bcb683f52a8b2)), closes [#469](https://github.com/Tauri-EPO/whatsapp-mcp/issues/469)
* bump pypdf to 6.19.0 and pyjwt to 2.15.0 (security) ([#443](https://github.com/Tauri-EPO/whatsapp-mcp/issues/443)) ([3545566](https://github.com/Tauri-EPO/whatsapp-mcp/commit/354556679c4837d3e1ca073dc9ef880ce898bf4e))
* bump whatsmeow to v0.0.0-20261007111105-c386243a72ba ([#498](https://github.com/Tauri-EPO/whatsapp-mcp/issues/498)) ([8d17f97](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8d17f97e4b5a3d4c40b4692e6ec9a49503073dd7))

## [2.0.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.6.0...v2.0.0) (2026-09-12)


### ⚠ BREAKING CHANGES

* **docker:** the `whisper` compose profile is gone. A stack with COMPOSE_PROFILES=whisper fails its next `up` with an unknown service. Migration: remove COMPOSE_PROFILES from the environment, run whisper.cpp's image yourself (docs/DOCKER.md "Voice-note transcription" has a compose that attaches it to the stack's network; the old `<project>_whisper-models` volume still holds the downloaded model and can be reused), and set WHISPER_URL=http://whisper:8178/inference. WHISPER_MODEL_NAME, WHISPER_THREADS, WHISPER_MEM_LIMIT and WHISPER_CPUS belong to that project now, not to this stack.

### Features

* **docker:** take whisper out of the compose files; the server only knows WHISPER_URL ([#435](https://github.com/Tauri-EPO/whatsapp-mcp/issues/435)) ([154b960](https://github.com/Tauri-EPO/whatsapp-mcp/commit/154b960a5e55543d010e590fcc53fc440ec99821)), closes [#434](https://github.com/Tauri-EPO/whatsapp-mcp/issues/434)

## [1.6.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.5.1...v1.6.0) (2026-09-12)


### Features

* **docker:** one whisper shared by every stack on the host ([#427](https://github.com/Tauri-EPO/whatsapp-mcp/issues/427)) ([f26a203](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f26a2038d903e68c4f37e12682e92667e504bde2)), closes [#424](https://github.com/Tauri-EPO/whatsapp-mcp/issues/424)
* **mcp:** send_file / send_audio_message accept the bytes inline (media_base64) ([#433](https://github.com/Tauri-EPO/whatsapp-mcp/issues/433)) ([4511689](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4511689384fbdb0437139b5754234d33d833c879)), closes [#423](https://github.com/Tauri-EPO/whatsapp-mcp/issues/423)


### Bug fixes

* **scripts:** smoke.sh probes the whisper at WHISPER_URL, not a fixed 127.0.0.1:8178 ([#429](https://github.com/Tauri-EPO/whatsapp-mcp/issues/429)) ([c92dcc0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c92dcc08945f8c15cc7e2ab4319e5502e84b9c59)), closes [#425](https://github.com/Tauri-EPO/whatsapp-mcp/issues/425)


### Dependencies

* bump ggml-org/whisper.cpp digest in both compose files ([#431](https://github.com/Tauri-EPO/whatsapp-mcp/issues/431)) ([d1cd77d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d1cd77d4c280fb14f78e14c8c8946f8c224cdddd)), closes [#420](https://github.com/Tauri-EPO/whatsapp-mcp/issues/420)
* Bump golang.org/x/sys ([#421](https://github.com/Tauri-EPO/whatsapp-mcp/issues/421)) ([8654adb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8654adb242f78f4a25c027bc1f327907f59cd3c3))
* Update mcp[cli] requirement ([#422](https://github.com/Tauri-EPO/whatsapp-mcp/issues/422)) ([762612c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/762612c022811b54f2652ffd0019ee6e522e77e7))

## [1.5.1](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.5.0...v1.5.1) (2026-09-09)


### Bug fixes

* **bridge:** the store is opened through os.Root, so a symlink cannot lead a delete or a read outside it ([#419](https://github.com/Tauri-EPO/whatsapp-mcp/issues/419)) ([42bbd43](https://github.com/Tauri-EPO/whatsapp-mcp/commit/42bbd430dd4caf63c082d1907256f4332e291c0f))
* **scripts:** smoke.sh catches a whisper container orphaned by a redeploy ([#416](https://github.com/Tauri-EPO/whatsapp-mcp/issues/416)) ([18e6d83](https://github.com/Tauri-EPO/whatsapp-mcp/commit/18e6d831a37d27479e7a4f853b3998f206d6526a)), closes [#415](https://github.com/Tauri-EPO/whatsapp-mcp/issues/415)

## [1.5.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.4.0...v1.5.0) (2026-09-08)


### Features

* **scripts:** smoke.sh works against manager-owned stacks ([#384](https://github.com/Tauri-EPO/whatsapp-mcp/issues/384)) ([cc2337a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cc2337a0f996a5fe915b48acf47152b690d13e90)), closes [#380](https://github.com/Tauri-EPO/whatsapp-mcp/issues/380)


### Bug fixes

* a media row with no key is a permanent miss, not a retry ([#401](https://github.com/Tauri-EPO/whatsapp-mcp/issues/401)) ([e3b27ba](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e3b27ba0beff81edcf858b86717ab8414c1d9798)), closes [#392](https://github.com/Tauri-EPO/whatsapp-mcp/issues/392)
* audio the sender's phone no longer has is recorded, not re-fetched ([#391](https://github.com/Tauri-EPO/whatsapp-mcp/issues/391)) ([18ff6bc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/18ff6bc04b75aa60221effa0432d0c137619fb29)), closes [#378](https://github.com/Tauri-EPO/whatsapp-mcp/issues/378)
* **bridge:** gofmt group_members_test.go so the lint gate is green on main ([#405](https://github.com/Tauri-EPO/whatsapp-mcp/issues/405)) ([0097a14](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0097a14b64b0f300ada44721b86c1d7937cf258a))
* **bridge:** record which namespace a stored sender belongs to ([#383](https://github.com/Tauri-EPO/whatsapp-mcp/issues/383)) ([aac47c2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/aac47c20161bce864e5704ca8f3f041688a7404f)), closes [#375](https://github.com/Tauri-EPO/whatsapp-mcp/issues/375)
* **bridge:** the group owner comes back dual-addressed, like a participant ([#400](https://github.com/Tauri-EPO/whatsapp-mcp/issues/400)) ([f1c589e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f1c589eaa0a9b5da0b43e5ea6d7df102bc96e5fb)), closes [#396](https://github.com/Tauri-EPO/whatsapp-mcp/issues/396)
* gofmt -s on that one file (two lines of alignment), nothing else. ([0097a14](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0097a14b64b0f300ada44721b86c1d7937cf258a))
* **mcp:** "ok [@you](https://github.com/you)" is a closing message for the ordinary rule too ([#414](https://github.com/Tauri-EPO/whatsapp-mcp/issues/414)) ([ef40edf](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ef40edffee12f349ec7f33d5751ab2b79a848545)), closes [#411](https://github.com/Tauri-EPO/whatsapp-mcp/issues/411)
* **mcp:** a mention that only says "ok" no longer counts as waiting ([#404](https://github.com/Tauri-EPO/whatsapp-mcp/issues/404)) ([b198e70](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b198e70d12c521d02e4b1bc1af0893402831ecc9)), closes [#395](https://github.com/Tauri-EPO/whatsapp-mcp/issues/395)
* **mcp:** a third party's "ok" no longer hides a pending mention ([#410](https://github.com/Tauri-EPO/whatsapp-mcp/issues/410)) ([40f0ef3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/40f0ef3fd6073ee4df9bea726c4012e44d22680f))
* **mcp:** a whisper outage no longer parks a voice note for ever ([#386](https://github.com/Tauri-EPO/whatsapp-mcp/issues/386)) ([bc0a10d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/bc0a10d16c7fb12a9244267d3ac49ac12c8bb6e5)), closes [#377](https://github.com/Tauri-EPO/whatsapp-mcp/issues/377)
* **mcp:** py-modules lists every module, and the tree test keeps it that way ([#403](https://github.com/Tauri-EPO/whatsapp-mcp/issues/403)) ([fdfd952](https://github.com/Tauri-EPO/whatsapp-mcp/commit/fdfd952d3dcd18f43b9c3734baa1bd5cddf9fd0d)), closes [#398](https://github.com/Tauri-EPO/whatsapp-mcp/issues/398)
* **mcp:** status@broadcast is the status feed, not a conversation ([#387](https://github.com/Tauri-EPO/whatsapp-mcp/issues/387)) ([b68c447](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b68c4475ce912f84761ed812a5a488574a25c6c7))
* **mcp:** the sender's namespace comes from the store, not from its length ([#389](https://github.com/Tauri-EPO/whatsapp-mcp/issues/389)) ([a48e857](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a48e85749fb1eb43c5ca0010e5bd0156980ac405)), closes [#375](https://github.com/Tauri-EPO/whatsapp-mcp/issues/375)


### Refactoring

* **bridge:** timing knobs live on Bridge, testBridge drains its own pool ([#390](https://github.com/Tauri-EPO/whatsapp-mcp/issues/390)) ([971ce81](https://github.com/Tauri-EPO/whatsapp-mcp/commit/971ce819eb9ff88d4178e4188c47b64bd721154b)), closes [#382](https://github.com/Tauri-EPO/whatsapp-mcp/issues/382)

## [1.4.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.3.0...v1.4.0) (2026-09-08)


### Features

* **mcp:** every attachment is an MCP resource, and list_media links to it ([#372](https://github.com/Tauri-EPO/whatsapp-mcp/issues/372)) ([2b8bd89](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2b8bd89e740782b23d3fa7793521d615c182c75e)), closes [#367](https://github.com/Tauri-EPO/whatsapp-mcp/issues/367)
* **mcp:** read_media downscales images for the model ([#374](https://github.com/Tauri-EPO/whatsapp-mcp/issues/374)) ([3ab583d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3ab583d44e528ad33c3917e655f994f3021b0244))
* **mcp:** read_media renders PDF pages as images ([#376](https://github.com/Tauri-EPO/whatsapp-mcp/issues/376)) ([118113f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/118113fb7c3cad9c3806fb13715a1be401366ce1)), closes [#368](https://github.com/Tauri-EPO/whatsapp-mcp/issues/368)
* **mcp:** read_media returns non-image media as typed content blocks ([#370](https://github.com/Tauri-EPO/whatsapp-mcp/issues/370)) ([9306b96](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9306b96f0738e2a6a098dc742223e5c4e21920a0))


### Bug fixes

* **mcp:** one triage row for a contact known under both spellings ([#373](https://github.com/Tauri-EPO/whatsapp-mcp/issues/373)) ([9ffe1fa](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9ffe1fab8838c33aef7cee7c668ca33684da0171)), closes [#366](https://github.com/Tauri-EPO/whatsapp-mcp/issues/366)
* **mcp:** the group-mention stream obeys the triage notes too ([#369](https://github.com/Tauri-EPO/whatsapp-mcp/issues/369)) ([ded3696](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ded36968656519df9a8ce3429ee460938121ac38)), closes [#361](https://github.com/Tauri-EPO/whatsapp-mcp/issues/361)

## [1.3.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.2.0...v1.3.0) (2026-09-08)


### Features

* **bridge:** bound and cancel automatic media downloads ([#348](https://github.com/Tauri-EPO/whatsapp-mcp/issues/348)) ([4c5ed3b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4c5ed3bccaef2832eefc495a1f3cfd39ef2d862a)), closes [#320](https://github.com/Tauri-EPO/whatsapp-mcp/issues/320)
* **bridge:** cache group rosters in a group_members table ([#327](https://github.com/Tauri-EPO/whatsapp-mcp/issues/327)) ([3f51ce6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3f51ce6721a72db756b7f9dd7c4b2fd7f37fd43b))
* **bridge:** mark a whole chat read without listing message IDs ([#304](https://github.com/Tauri-EPO/whatsapp-mcp/issues/304)) ([ff2745f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ff2745f464cc2398a64d4d9cff2d126e81e2b996)), closes [#291](https://github.com/Tauri-EPO/whatsapp-mcp/issues/291)
* **bridge:** store mentions and expose the owner identity ([#326](https://github.com/Tauri-EPO/whatsapp-mcp/issues/326)) ([952afc8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/952afc81446fa86854828e9120d7484ffce89064))
* **mcp:** a per-tool latency histogram on /metrics ([#359](https://github.com/Tauri-EPO/whatsapp-mcp/issues/359)) ([0bbb1eb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0bbb1ebc0ee7ee34b2506d5053ca08c9a11d9155)), closes [#322](https://github.com/Tauri-EPO/whatsapp-mcp/issues/322)
* **mcp:** bridge_status reports the published endpoint certificate expiry ([#300](https://github.com/Tauri-EPO/whatsapp-mcp/issues/300)) ([a2e54d7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a2e54d73a45ec7285c2571aef6ade95376531335)), closes [#277](https://github.com/Tauri-EPO/whatsapp-mcp/issues/277)
* **mcp:** bridge_status reports whether whisper is available ([#295](https://github.com/Tauri-EPO/whatsapp-mcp/issues/295)) ([1a99299](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1a992993b10b3fd76353f7f7f1e6ca89db3717bd)), closes [#284](https://github.com/Tauri-EPO/whatsapp-mcp/issues/284)
* **mcp:** chat_jid takes a list, exclude_chat_jid mirrors it, message_stats counts a query ([#303](https://github.com/Tauri-EPO/whatsapp-mcp/issues/303)) ([40320d4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/40320d451e85db6e3caae87cfdce79139c3ef1db)), closes [#289](https://github.com/Tauri-EPO/whatsapp-mcp/issues/289)
* **mcp:** coverage reports the voice-note transcription backlog ([#363](https://github.com/Tauri-EPO/whatsapp-mcp/issues/363)) ([42141f4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/42141f43270df0a747c1fe6604dc0936a989fdb8)), closes [#334](https://github.com/Tauri-EPO/whatsapp-mcp/issues/334)
* **mcp:** coverage takes a window and lists which chats to backfill ([#311](https://github.com/Tauri-EPO/whatsapp-mcp/issues/311)) ([56c900c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/56c900c6ad9b7407691020e814a0e5e1d96be438))
* **mcp:** get_contact_chats includes the groups a contact belongs to ([#340](https://github.com/Tauri-EPO/whatsapp-mcp/issues/340)) ([8aad048](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8aad0480229db03ca618d4dc2bdfe37fcf410b44)), closes [#288](https://github.com/Tauri-EPO/whatsapp-mcp/issues/288)
* **mcp:** mark a chat handled or snoozed so list_unanswered stops repeating it ([#328](https://github.com/Tauri-EPO/whatsapp-mcp/issues/328)) ([52d1213](https://github.com/Tauri-EPO/whatsapp-mcp/commit/52d1213498089dc7c2ec9b33fc2188438f42f8b1)), closes [#287](https://github.com/Tauri-EPO/whatsapp-mcp/issues/287)
* **mcp:** mentions_me filter and group mentions in triage ([#330](https://github.com/Tauri-EPO/whatsapp-mcp/issues/330)) ([d763f48](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d763f4851b6d238df4486a10685205b6d19e8fca))
* **mcp:** notes for chats, contacts and messages ([#306](https://github.com/Tauri-EPO/whatsapp-mcp/issues/306)) ([58319eb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/58319eb71c5385677c1b44475220e02acac3e757))
* **mcp:** notes inline in listings, compact for append keys ([#308](https://github.com/Tauri-EPO/whatsapp-mcp/issues/308)) ([b473bf5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b473bf5cfa3b4c3ac4dd7a28d4158437c7badc74)), closes [#286](https://github.com/Tauri-EPO/whatsapp-mcp/issues/286)
* **mcp:** rank audio hits with an FTS5 index over transcripts ([#299](https://github.com/Tauri-EPO/whatsapp-mcp/issues/299)) ([85b5a73](https://github.com/Tauri-EPO/whatsapp-mcp/commit/85b5a73e00e64a6f885e3622167a7bbf39e068b0)), closes [#275](https://github.com/Tauri-EPO/whatsapp-mcp/issues/275)
* **mcp:** read_media returns the file's bytes, not a server path ([#325](https://github.com/Tauri-EPO/whatsapp-mcp/issues/325)) ([217365f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/217365fad3df6f70d4104e2b8f8fe1ca4f2ce0fc))
* **mcp:** read_media(as_text=True) reads PDF, DOCX and XLSX as text ([#329](https://github.com/Tauri-EPO/whatsapp-mcp/issues/329)) ([6f6863c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6f6863c536d8054d1a0db8053ac2170f8da04305))
* **mcp:** return the name a contact gave themselves beside the one you saved ([#310](https://github.com/Tauri-EPO/whatsapp-mcp/issues/310)) ([9ac3ffa](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9ac3ffa5c0301d9b2d101abd7564ed98e4f9a4f0)), closes [#280](https://github.com/Tauri-EPO/whatsapp-mcp/issues/280)
* **mcp:** sanitise name fields instead of wrapping them ([#302](https://github.com/Tauri-EPO/whatsapp-mcp/issues/302)) ([4cf4c12](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4cf4c12136a87adb5deabb13f0c121dd124700c6)), closes [#273](https://github.com/Tauri-EPO/whatsapp-mcp/issues/273)
* **mcp:** TRANSCRIBE_ON_INGEST can fetch uncached voice notes ([#296](https://github.com/Tauri-EPO/whatsapp-mcp/issues/296)) ([3f52ae0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3f52ae0425cbf436548ceb60c560ea2c0aefc79c)), closes [#276](https://github.com/Tauri-EPO/whatsapp-mcp/issues/276)
* **mcp:** triage filters on list_unread, min_messages on list_unanswered ([#358](https://github.com/Tauri-EPO/whatsapp-mcp/issues/358)) ([4fb46cc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4fb46cce7b10f43707f9179f384f604c97aeea8c))


### Bug fixes

* **bridge:** one canonical UTC spelling for every stored timestamp ([#297](https://github.com/Tauri-EPO/whatsapp-mcp/issues/297)) ([2e525da](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2e525dab13d5df69a9c0d5b877c69933aa56076c))
* **bridge:** one media transfer per destination file ([#345](https://github.com/Tauri-EPO/whatsapp-mcp/issues/345)) ([b9a1a35](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b9a1a3569d08e4ba102bea31bd3dbf6b8ee282b9)), closes [#319](https://github.com/Tauri-EPO/whatsapp-mcp/issues/319)
* **bridge:** repair timestamps an older bridge wrote after the migration ([#352](https://github.com/Tauri-EPO/whatsapp-mcp/issues/352)) ([9a651ab](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9a651ab654acdfd60eedaf490f53763aa134aced)), closes [#335](https://github.com/Tauri-EPO/whatsapp-mcp/issues/335)
* **bridge:** the StreamReplaced delay is a Bridge field, and CI runs -race ([#365](https://github.com/Tauri-EPO/whatsapp-mcp/issues/365)) ([a2669e4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a2669e4051ce7129907545613610e38d3026b147))
* **mcp:** a page size below 1 is refused instead of paging forever ([#356](https://github.com/Tauri-EPO/whatsapp-mcp/issues/356)) ([da8d2e6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/da8d2e65e1d758641cc55dd036211de264e450ad)), closes [#309](https://github.com/Tauri-EPO/whatsapp-mcp/issues/309)
* **mcp:** denying download_media stops the implicit fetches too ([#362](https://github.com/Tauri-EPO/whatsapp-mcp/issues/362)) ([97a9e7e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/97a9e7e48ce4ce99fe5af61805d4039f32b76d1b)), closes [#350](https://github.com/Tauri-EPO/whatsapp-mcp/issues/350)
* **mcp:** every matching transcript is a candidate, so a scoped count is exact ([#343](https://github.com/Tauri-EPO/whatsapp-mcp/issues/343)) ([ba90a03](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ba90a034346fd6e666a0a01c66cae689a34c42d9)), closes [#316](https://github.com/Tauri-EPO/whatsapp-mcp/issues/316)
* **mcp:** keep LIDs out of the phone-number fields ([#305](https://github.com/Tauri-EPO/whatsapp-mcp/issues/305)) ([34401ab](https://github.com/Tauri-EPO/whatsapp-mcp/commit/34401abdc625d4b82c23331e09992519c2db4cf1)), closes [#281](https://github.com/Tauri-EPO/whatsapp-mcp/issues/281)
* **mcp:** note searches walk their matches in bounded batches ([#353](https://github.com/Tauri-EPO/whatsapp-mcp/issues/353)) ([5887c24](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5887c2420f9bd6f29c8b72f8f494ca435c9db02c)), closes [#315](https://github.com/Tauri-EPO/whatsapp-mcp/issues/315)
* **mcp:** one listing row for a contact known under both spellings ([#364](https://github.com/Tauri-EPO/whatsapp-mcp/issues/364)) ([f056003](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f056003616683ec6bb6f2bcfb6ce90c1bfe42369))
* **mcp:** page messages on the full store key so forwarded copies are not skipped ([#342](https://github.com/Tauri-EPO/whatsapp-mcp/issues/342)) ([c0d5c7a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c0d5c7a2875a7e7cccdc6f3905e8172d2063d48c)), closes [#313](https://github.com/Tauri-EPO/whatsapp-mcp/issues/313)
* **mcp:** sanitise and wrap the group topic and the poll question ([#360](https://github.com/Tauri-EPO/whatsapp-mcp/issues/360)) ([a1540f6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a1540f60db31244b0d066697188ba4470236706f)), closes [#332](https://github.com/Tauri-EPO/whatsapp-mcp/issues/332)
* **mcp:** shape list_chats, and refuse arguments no tool declares ([#307](https://github.com/Tauri-EPO/whatsapp-mcp/issues/307)) ([15acb59](https://github.com/Tauri-EPO/whatsapp-mcp/commit/15acb590bc09618ac6295f47083dbfb9553459cd)), closes [#282](https://github.com/Tauri-EPO/whatsapp-mcp/issues/282)
* **mcp:** the ingest walk advances past audio it cannot read ([#347](https://github.com/Tauri-EPO/whatsapp-mcp/issues/347)) ([1194e74](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1194e7473359f70dcbf744a345cb52bad8491ad4)), closes [#314](https://github.com/Tauri-EPO/whatsapp-mcp/issues/314)
* **mcp:** the ingest worker obeys the tool policy ([#349](https://github.com/Tauri-EPO/whatsapp-mcp/issues/349)) ([d14b249](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d14b24998959072a11bf8546db20f27ebebd479c)), closes [#331](https://github.com/Tauri-EPO/whatsapp-mcp/issues/331)


### Performance

* **mcp:** context windows seek the neighbours instead of ranking the chat ([#344](https://github.com/Tauri-EPO/whatsapp-mcp/issues/344)) ([a5731e7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a5731e720e6ffd1e5c20872c31cee795ccb947c3)), closes [#312](https://github.com/Tauri-EPO/whatsapp-mcp/issues/312)
* **mcp:** count a media page's copies instead of the whole archive ([#354](https://github.com/Tauri-EPO/whatsapp-mcp/issues/354)) ([81f0379](https://github.com/Tauri-EPO/whatsapp-mcp/commit/81f037979840ebfb6934c38ff690a711ad5a1685)), closes [#317](https://github.com/Tauri-EPO/whatsapp-mcp/issues/317)
* **mcp:** find a transcript's index entry by rowid instead of reading the index ([#346](https://github.com/Tauri-EPO/whatsapp-mcp/issues/346)) ([145bb5b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/145bb5b132a4d691d4c1a9dcff458db07d77e72a)), closes [#321](https://github.com/Tauri-EPO/whatsapp-mcp/issues/321)
* **mcp:** look a cached file up by name instead of scanning the chat ([#357](https://github.com/Tauri-EPO/whatsapp-mcp/issues/357)) ([4dbfd3d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4dbfd3d6d3fd0d13ea6c0b891c8eabd9a9101cf0)), closes [#318](https://github.com/Tauri-EPO/whatsapp-mcp/issues/318)

## [1.2.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.1.0...v1.2.0) (2026-09-07)


### Features

* **bridge:** enforce WHATSAPP_ALLOW_TOOLS / _DENY_TOOLS on the REST endpoints ([#264](https://github.com/Tauri-EPO/whatsapp-mcp/issues/264)) ([8c829b9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8c829b9220cd26a53bf889d73bf3b6f660c58cc2)), closes [#255](https://github.com/Tauri-EPO/whatsapp-mcp/issues/255)
* exclude_groups keeps direct conversations only ([#263](https://github.com/Tauri-EPO/whatsapp-mcp/issues/263)) ([c1e2336](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c1e2336487046ebfcd4afbdc93f717de6856b0b9)), closes [#256](https://github.com/Tauri-EPO/whatsapp-mcp/issues/256)
* **mcp:** list_messages(query=...) also matches stored voice-note transcripts ([#267](https://github.com/Tauri-EPO/whatsapp-mcp/issues/267)) ([3ffa34e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3ffa34ee88fefabfc1250f036dde91f63982c99c)), closes [#254](https://github.com/Tauri-EPO/whatsapp-mcp/issues/254)
* **mcp:** transcribe inbound voice notes in the background (TRANSCRIBE_ON_INGEST) ([#265](https://github.com/Tauri-EPO/whatsapp-mcp/issues/265)) ([21f7d9d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/21f7d9d6da1ff054eb51bdf98e2691acf430eaf9))


### Bug fixes

* compare after/before against a normalised timestamp in every message query ([#266](https://github.com/Tauri-EPO/whatsapp-mcp/issues/266)) ([14841c2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/14841c2a7486d5d619e29751e82b08bf7b5447c5)), closes [#253](https://github.com/Tauri-EPO/whatsapp-mcp/issues/253)


### Refactoring

* one phone-book lookup, one age clock, one message-field list ([#269](https://github.com/Tauri-EPO/whatsapp-mcp/issues/269)) ([bf17757](https://github.com/Tauri-EPO/whatsapp-mcp/commit/bf17757c774fb2ea0acfa077b3f47b502884d2fd)), closes [#257](https://github.com/Tauri-EPO/whatsapp-mcp/issues/257)


### Dependencies

* bump ggml-org/whisper.cpp from main to main ([#262](https://github.com/Tauri-EPO/whatsapp-mcp/issues/262)) ([ed4ce35](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ed4ce35648c54ec89a7e3b4743b39809994bb7a9))

## [1.1.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v1.0.0...v1.1.0) (2026-09-07)


### Features

* cache voice-note transcripts in notes.db and expose them in list_messages ([#246](https://github.com/Tauri-EPO/whatsapp-mcp/issues/246)) ([4511df7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4511df74feef674de05a6af9748630b07520173f)), closes [#221](https://github.com/Tauri-EPO/whatsapp-mcp/issues/221)
* compact responses for bulk reads (fields, omit_nulls, max_content_chars, count_only) ([#252](https://github.com/Tauri-EPO/whatsapp-mcp/issues/252)) ([159de8e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/159de8efdc453e6a9fa91000f3c707a05fca730f)), closes [#223](https://github.com/Tauri-EPO/whatsapp-mcp/issues/223)
* coverage tool reporting archive extent and sync gaps ([#244](https://github.com/Tauri-EPO/whatsapp-mcp/issues/244)) ([fec27af](https://github.com/Tauri-EPO/whatsapp-mcp/commit/fec27afd22fcffaf778ee5cf61c547b254de742a)), closes [#229](https://github.com/Tauri-EPO/whatsapp-mcp/issues/229)
* dry_run on send_message, send_file, edit_message ([#250](https://github.com/Tauri-EPO/whatsapp-mcp/issues/250)) ([3c43cda](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3c43cda5818f0720a7c403812d37050429908df0)), closes [#232](https://github.com/Tauri-EPO/whatsapp-mcp/issues/232)
* export_messages streams the archive to NDJSON on disk ([#249](https://github.com/Tauri-EPO/whatsapp-mcp/issues/249)) ([372c649](https://github.com/Tauri-EPO/whatsapp-mcp/commit/372c649d3ac44463ad7c93968e3d8606609d10ce)), closes [#227](https://github.com/Tauri-EPO/whatsapp-mcp/issues/227)
* list_messages filters from_me, has_media, media_type, exclude_groups ([#235](https://github.com/Tauri-EPO/whatsapp-mcp/issues/235)) ([602628d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/602628ddb2ad6cc4baeec0c9c6fb3a5eefee5ac6)), closes [#224](https://github.com/Tauri-EPO/whatsapp-mcp/issues/224)
* list_unanswered — chats where the other side spoke last ([#248](https://github.com/Tauri-EPO/whatsapp-mcp/issues/248)) ([9bd28e8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9bd28e84a6bcf8cd44c0540a45534ec56e1093da)), closes [#219](https://github.com/Tauri-EPO/whatsapp-mcp/issues/219)
* list_unread exclude_groups and max_age_days ([#241](https://github.com/Tauri-EPO/whatsapp-mcp/issues/241)) ([82f3aa7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/82f3aa730c92b8b76578cefbb2251820249b5506)), closes [#225](https://github.com/Tauri-EPO/whatsapp-mcp/issues/225)
* mark message content as untrusted in tool descriptions and responses ([#251](https://github.com/Tauri-EPO/whatsapp-mcp/issues/251)) ([54edbf1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/54edbf12e32c23b682ad0d4ba765068791467a0d)), closes [#231](https://github.com/Tauri-EPO/whatsapp-mcp/issues/231)
* message_stats tool for counts by chat, day, month or sender ([#243](https://github.com/Tauri-EPO/whatsapp-mcp/issues/243)) ([1cd6972](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1cd6972b897e28ac88e3193508a87f10091eaaef)), closes [#228](https://github.com/Tauri-EPO/whatsapp-mcp/issues/228)
* paginate list_group_members ([#236](https://github.com/Tauri-EPO/whatsapp-mcp/issues/236)) ([284bddb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/284bddb3effe843684ecc9c20a6142dda731bcde)), closes [#226](https://github.com/Tauri-EPO/whatsapp-mcp/issues/226)
* request_history tool for on-demand history sync ([#239](https://github.com/Tauri-EPO/whatsapp-mcp/issues/239)) ([f1f6797](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f1f67975407a0a592b12eb97d6af401b1a6c49ad)), closes [#220](https://github.com/Tauri-EPO/whatsapp-mcp/issues/220)
* return media notes wherever media is surfaced, and prompt the agent to annotate ([#238](https://github.com/Tauri-EPO/whatsapp-mcp/issues/238)) ([1d7abf6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1d7abf658b2150b58b51ef3362cc6c46809cf674)), closes [#222](https://github.com/Tauri-EPO/whatsapp-mcp/issues/222)
* WHATSAPP_ALLOW_TOOLS / WHATSAPP_DENY_TOOLS per-tool allow/deny ([#247](https://github.com/Tauri-EPO/whatsapp-mcp/issues/247)) ([4109b6e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4109b6ec5d2baf30fbd7f1d07121c34e1076218e))
* WHATSAPP_READ_ONLY hides and refuses mutating tools (server + bridge) ([#242](https://github.com/Tauri-EPO/whatsapp-mcp/issues/242)) ([23176b7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/23176b772d91112a176e65cf004055c4da55cb0d))


### Bug fixes

* fall back to the phone book for chats stored without a name ([#245](https://github.com/Tauri-EPO/whatsapp-mcp/issues/245)) ([a185f63](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a185f631e7288686c1acbc3235eaa505c47a1635)), closes [#230](https://github.com/Tauri-EPO/whatsapp-mcp/issues/230)
* resolve list_chats' last message by ordering, not timestamp equality ([#237](https://github.com/Tauri-EPO/whatsapp-mcp/issues/237)) ([b2b813d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b2b813db281193e37d68eebfd9d24e46ee2d14f0)), closes [#218](https://github.com/Tauri-EPO/whatsapp-mcp/issues/218)

## [1.0.0](https://github.com/Tauri-EPO/whatsapp-mcp/compare/v0.6.0...v1.0.0) (2026-09-05)


### ⚠ BREAKING CHANGES

* **mcp:** the three tools return the page envelope instead of a bare list.
* **mcp:** failed tool calls return {"error": {...}} instead of {"success": false} / [] / None. Successful shapes are unchanged.
* **mcp:** tool parameter names and order changed; clients calling by name must update (see docs/TOOLS.md conventions).
* **mcp:** requires mcp>=2.1.1 and cryptography>=50; Intel macOS is no longer a supported install target for this fork.

### release

* adopt Release Please for automated versioning/changelog ([#15](https://github.com/Tauri-EPO/whatsapp-mcp/issues/15)) ([bef1a96](https://github.com/Tauri-EPO/whatsapp-mcp/commit/bef1a966ef254947f37833d06549665901133890))


### Features

* /api/version and build identity for both images ([#86](https://github.com/Tauri-EPO/whatsapp-mcp/issues/86)) ([52f6644](https://github.com/Tauri-EPO/whatsapp-mcp/commit/52f664423c63e824d27be262f6402fbc30f23db5)), closes [#56](https://github.com/Tauri-EPO/whatsapp-mcp/issues/56)
* add explicit message read receipts ([#201](https://github.com/Tauri-EPO/whatsapp-mcp/issues/201)) ([e35224e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e35224e182fe06632ae0436949dda3cded544b17))
* add image media support in webhook forwarding ([#45](https://github.com/Tauri-EPO/whatsapp-mcp/issues/45)) ([43d7794](https://github.com/Tauri-EPO/whatsapp-mcp/commit/43d7794d8e003dc72fb9dba3b55eacee479753c8))
* **bridge:** --full-history-pair flag to request full history at pair time ([#37](https://github.com/Tauri-EPO/whatsapp-mcp/issues/37)) ([59b834f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/59b834fcba2b0d9994d6a21946aae59ab65cff99))
* **bridge:** add macOS launchd installer ([#116](https://github.com/Tauri-EPO/whatsapp-mcp/issues/116)) ([dbc63ae](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dbc63ae81b6c0d1e11fa9a06122522f1ce00e56b))
* **bridge:** add on-demand history sync for a single chat ([#168](https://github.com/Tauri-EPO/whatsapp-mcp/issues/168)) ([f44440b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f44440b5874dba67c3daff2709458b2c45d7e1f7))
* **bridge:** add outbound webhook opt-out ([#204](https://github.com/Tauri-EPO/whatsapp-mcp/issues/204)) ([6c3f3fe](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6c3f3fe2763584879166b5f92834cf7635d16a58))
* **bridge:** add support for stickers ([#110](https://github.com/Tauri-EPO/whatsapp-mcp/issues/110)) ([5d98686](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5d98686b6007c768cefcbd314f2b2232724d0db4))
* **bridge:** capture incoming WhatsApp call events ([#39](https://github.com/Tauri-EPO/whatsapp-mcp/issues/39)) ([4f1664a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4f1664a9e54858e0b48f1d417fd4aee9ea3bbf35))
* **bridge:** configurable linked-device name via WHATSAPP_DEVICE_NAME ([#157](https://github.com/Tauri-EPO/whatsapp-mcp/issues/157)) ([1a71032](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1a71032fd878c19eea346292f147350fadb4d818)), closes [#156](https://github.com/Tauri-EPO/whatsapp-mcp/issues/156)
* **bridge:** decode poll votes from history sync; report undecodable votes ([#92](https://github.com/Tauri-EPO/whatsapp-mcp/issues/92)) ([67d0ed7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/67d0ed793ac912cfd0d96303c591ef556c4c8c0d)), closes [#59](https://github.com/Tauri-EPO/whatsapp-mcp/issues/59)
* **bridge:** forward reaction webhook events ([#129](https://github.com/Tauri-EPO/whatsapp-mcp/issues/129)) ([2c8062f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2c8062fc1990580fe2172b0d88bc1db30d0100cb))
* **bridge:** media auto-download switch, retention sweep, store size in health ([#91](https://github.com/Tauri-EPO/whatsapp-mcp/issues/91)) ([cf19f6b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cf19f6bc94eba8c0bbac6a8d28d7240ed01f302f)), closes [#60](https://github.com/Tauri-EPO/whatsapp-mcp/issues/60)
* **bridge:** persist chat read state from read receipts + history-sync backfill ([#155](https://github.com/Tauri-EPO/whatsapp-mcp/issues/155)) ([6c6ec00](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6c6ec006a1e67d236172425dbb96a74d6cb9c7c3))
* **bridge:** recover expired media via WhatsApp media-retry ([#21](https://github.com/Tauri-EPO/whatsapp-mcp/issues/21)) ([e9a307c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e9a307c5a7d876c76f9093f54f84fa7e1ee85ca7)), closes [#6](https://github.com/Tauri-EPO/whatsapp-mcp/issues/6)
* **bridge:** refuse to start when another bridge holds the same store ([#24](https://github.com/Tauri-EPO/whatsapp-mcp/issues/24)) ([3f27cd1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3f27cd18282de29ae47d3dccd53f884b660dfce3)), closes [#11](https://github.com/Tauri-EPO/whatsapp-mcp/issues/11)
* **bridge:** REST starts before pairing; /api/health is liveness, /api/ready readiness ([#85](https://github.com/Tauri-EPO/whatsapp-mcp/issues/85)) ([5a2e090](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5a2e090319efc1dd4379866456c10f24ffcea34a)), closes [#55](https://github.com/Tauri-EPO/whatsapp-mcp/issues/55)
* **bridge:** WHATSAPP_BRIDGE_BIND and WHATSAPP_BRIDGE_ALLOWED_HOSTS ([#90](https://github.com/Tauri-EPO/whatsapp-mcp/issues/90)) ([716a87a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/716a87a0fe73189008e9ad5ec064cecdc9b5adbd)), closes [#58](https://github.com/Tauri-EPO/whatsapp-mcp/issues/58)
* capture inbound reactions and add /api/react endpoint ([#108](https://github.com/Tauri-EPO/whatsapp-mcp/issues/108)) ([58645d5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/58645d53c57d619dd22454e4b52ab0c41538f445)), closes [#106](https://github.com/Tauri-EPO/whatsapp-mcp/issues/106)
* conversation allow-list (WHATSAPP_ALLOWED_CHATS) for least-privilege agents ([#39](https://github.com/Tauri-EPO/whatsapp-mcp/issues/39)) ([043dbfd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/043dbfdc9074a49d50c7980a6370b1f571fd187f)), closes [#15](https://github.com/Tauri-EPO/whatsapp-mcp/issues/15)
* delete_message tool (revoke for everyone / local delete) + /api/delete ([#41](https://github.com/Tauri-EPO/whatsapp-mcp/issues/41)) ([69b0bde](https://github.com/Tauri-EPO/whatsapp-mcp/commit/69b0bdef6caa79bf76b4e72e2783b05f7b24bb18)), closes [#16](https://github.com/Tauri-EPO/whatsapp-mcp/issues/16)
* Docker Compose stack for bridge + MCP over streamable HTTP ([#22](https://github.com/Tauri-EPO/whatsapp-mcp/issues/22)) ([a340663](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a3406638f56a466f11e7eab3e9ece870e3ecb448)), closes [#7](https://github.com/Tauri-EPO/whatsapp-mcp/issues/7)
* edit and forward messages ([#162](https://github.com/Tauri-EPO/whatsapp-mcp/issues/162)) ([99d2115](https://github.com/Tauri-EPO/whatsapp-mcp/commit/99d2115715eb0b3be6fe60bdc48af6d0b77e617e)), closes [#121](https://github.com/Tauri-EPO/whatsapp-mcp/issues/121)
* FTS5 full-text message search (accent-insensitive, whole words, operators) ([#38](https://github.com/Tauri-EPO/whatsapp-mcp/issues/38)) ([495588e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/495588e4c8444a649dfe971a888b1781c2bbde2e)), closes [#10](https://github.com/Tauri-EPO/whatsapp-mcp/issues/10)
* group management endpoints and tools, send_typing tool ([#161](https://github.com/Tauri-EPO/whatsapp-mcp/issues/161)) ([4c835b8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4c835b84b1cf3f35838f362693e2ebc6b4bdc8d6)), closes [#120](https://github.com/Tauri-EPO/whatsapp-mcp/issues/120)
* handle incoming media (images, audio, videos, documents) and show names in group messages ([#34](https://github.com/Tauri-EPO/whatsapp-mcp/issues/34)) ([141b9a1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/141b9a156e61f2ddd82380208dc3fca7455221c6))
* list_group_members tool + /api/group/members endpoint ([#40](https://github.com/Tauri-EPO/whatsapp-mcp/issues/40)) ([af4a299](https://github.com/Tauri-EPO/whatsapp-mcp/commit/af4a299bde46ad49620ee9849b53ef9f220070a4)), closes [#17](https://github.com/Tauri-EPO/whatsapp-mcp/issues/17)
* **mcp:** add @-mention support to send_message ([#190](https://github.com/Tauri-EPO/whatsapp-mcp/issues/190)) ([b86a57d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b86a57d3711f96ba3750d6a4eabf96f8279473b0))
* **mcp:** agent notes on media in notes.db (annotate/get/search_media_notes) ([#185](https://github.com/Tauri-EPO/whatsapp-mcp/issues/185)) ([7e8fc13](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7e8fc138d46bdd523396a8449490233446d0e211)), closes [#97](https://github.com/Tauri-EPO/whatsapp-mcp/issues/97)
* **mcp:** bearer-token auth for the http/sse transports (WHATSAPP_MCP_TOKEN) ([#33](https://github.com/Tauri-EPO/whatsapp-mcp/issues/33)) ([d869efb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d869efb2d5c71c53fd5c15fd98871738c04c43c6)), closes [#26](https://github.com/Tauri-EPO/whatsapp-mcp/issues/26)
* **mcp:** bridge_status tool ([#159](https://github.com/Tauri-EPO/whatsapp-mcp/issues/159)) ([69f65f0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/69f65f03f14239e1543a202ca48e0c29a1ebe72e)), closes [#118](https://github.com/Tauri-EPO/whatsapp-mcp/issues/118)
* **mcp:** cursor pagination with has_more on the list tools ([#157](https://github.com/Tauri-EPO/whatsapp-mcp/issues/157)) ([0ed507a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0ed507a8a25fb04f05c930f609d1c6ec677971e7)), closes [#110](https://github.com/Tauri-EPO/whatsapp-mcp/issues/110)
* **mcp:** expose deleted_at on revoked messages, optional include_deleted filter ([#69](https://github.com/Tauri-EPO/whatsapp-mcp/issues/69)) ([1b4fef9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1b4fef90ccfe81b499fcec38d451738328caaab9)), closes [#44](https://github.com/Tauri-EPO/whatsapp-mcp/issues/44)
* **mcp:** expose filename on list_messages / get_message_context ([#23](https://github.com/Tauri-EPO/whatsapp-mcp/issues/23)) ([a1fb223](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a1fb2231f299e59d33c792626411d63d7231fa37)), closes [#9](https://github.com/Tauri-EPO/whatsapp-mcp/issues/9)
* **mcp:** list_unread — unread inbound messages across chats in one call ([#160](https://github.com/Tauri-EPO/whatsapp-mcp/issues/160)) ([8aaf9a0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8aaf9a06e07d8c21aba7880302af350ad40aedb2)), closes [#119](https://github.com/Tauri-EPO/whatsapp-mcp/issues/119)
* **mcp:** media inventory (list_media, get_media_stats, bytes/sha256 on rows) ([#184](https://github.com/Tauri-EPO/whatsapp-mcp/issues/184)) ([a49f864](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a49f86497a2d228904381aa1a48ef75bfeb00365)), closes [#96](https://github.com/Tauri-EPO/whatsapp-mcp/issues/96)
* **mcp:** migrate to MCP Python SDK v2 and refresh dependencies ([#31](https://github.com/Tauri-EPO/whatsapp-mcp/issues/31)) ([da4774e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/da4774e07bfbc6f27529305bd4bc71ee21acc44a))
* **mcp:** one error envelope for every tool ([#156](https://github.com/Tauri-EPO/whatsapp-mcp/issues/156)) ([d4b76d9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d4b76d9dac87e253e4a3a36f1fe2409d2c259347)), closes [#116](https://github.com/Tauri-EPO/whatsapp-mcp/issues/116)
* **mcp:** one name for the chat argument, one argument order ([#155](https://github.com/Tauri-EPO/whatsapp-mcp/issues/155)) ([875d7bb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/875d7bbf6d9da2d93cef729ae4e09f81cb1d5f46)), closes [#115](https://github.com/Tauri-EPO/whatsapp-mcp/issues/115)
* **mcp:** optional bearer token on /metrics (WHATSAPP_MCP_METRICS_TOKEN) ([#196](https://github.com/Tauri-EPO/whatsapp-mcp/issues/196)) ([e692b79](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e692b79accecfb2ed3c8ca7ab4aec3d6d29c6844)), closes [#190](https://github.com/Tauri-EPO/whatsapp-mcp/issues/190)
* **mcp:** per-client rate limit and request body cap on the HTTP transport ([#79](https://github.com/Tauri-EPO/whatsapp-mcp/issues/79)) ([009e912](https://github.com/Tauri-EPO/whatsapp-mcp/commit/009e9127165fb647b3344627ed4b091f6848f2ef)), closes [#61](https://github.com/Tauri-EPO/whatsapp-mcp/issues/61)
* **mcp:** reuse the bridge token for HTTP auth when WHATSAPP_MCP_TOKEN is unset ([#78](https://github.com/Tauri-EPO/whatsapp-mcp/issues/78)) ([7662dad](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7662dad6583928bfb20d615b158edbde20d424ea)), closes [#57](https://github.com/Tauri-EPO/whatsapp-mcp/issues/57)
* **mcp:** support http and sse transports via env var ([#112](https://github.com/Tauri-EPO/whatsapp-mcp/issues/112)) ([f885c6c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f885c6c37a8512f6df7437c0779b32e10fb1823c))
* **mcp:** transcribe_audio tool with local whisper.cpp + compose profile ([#25](https://github.com/Tauri-EPO/whatsapp-mcp/issues/25)) ([953c945](https://github.com/Tauri-EPO/whatsapp-mcp/commit/953c945a67afe29acbf2200fc82549e75f946353)), closes [#8](https://github.com/Tauri-EPO/whatsapp-mcp/issues/8)
* **mcp:** unread_only filter on list_messages ([#84](https://github.com/Tauri-EPO/whatsapp-mcp/issues/84)) ([2b5278f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2b5278f3d3c12cc6500af8693ebe827012f74262)), closes [#70](https://github.com/Tauri-EPO/whatsapp-mcp/issues/70)
* native WhatsApp polls (creation, votes, tally) + get_poll_results tool ([#42](https://github.com/Tauri-EPO/whatsapp-mcp/issues/42)) ([c962968](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c962968aa78e135bdedc81c81585223ac6ba34f5)), closes [#19](https://github.com/Tauri-EPO/whatsapp-mcp/issues/19)
* on-demand media purge (POST /api/media/purge + purge_media tool, dry run default) ([#186](https://github.com/Tauri-EPO/whatsapp-mcp/issues/186)) ([dfe5602](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dfe56020abdd29e1446b4037139d56bf586f81c4)), closes [#98](https://github.com/Tauri-EPO/whatsapp-mcp/issues/98)
* **ops:** scripts/smoke.sh post-deploy check, run against the compose stack in CI ([#195](https://github.com/Tauri-EPO/whatsapp-mcp/issues/195)) ([eaa5cf9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/eaa5cf9ddf98937fedd10ecc346caf1037807e76))
* optional caption on send_file ([#193](https://github.com/Tauri-EPO/whatsapp-mcp/issues/193)) ([9f6324c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9f6324c92f6a30e3231d8337871e206014a2b66a))
* persist inbound quoted_message_id and add reply support to /api/send ([#109](https://github.com/Tauri-EPO/whatsapp-mcp/issues/109)) ([731e3eb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/731e3eb46ab94200396d92607c6b8e8f27c306d9)), closes [#107](https://github.com/Tauri-EPO/whatsapp-mcp/issues/107)
* send files and audio messages ([9a9fc25](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9a9fc2526da3f5fd5b663423ab8b80daa0b2e7e8))
* send tools return the sent message's id, chat and timestamp ([#158](https://github.com/Tauri-EPO/whatsapp-mcp/issues/158)) ([9c24c86](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9c24c8666c6b9241aee2d2f4bf3212f793fff12f)), closes [#117](https://github.com/Tauri-EPO/whatsapp-mcp/issues/117)
* structured JSON logs and /metrics on both processes ([#178](https://github.com/Tauri-EPO/whatsapp-mcp/issues/178)) ([a110cfc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a110cfcb830c12704ed3fe2c2f2431d12d0854ac)), closes [#133](https://github.com/Tauri-EPO/whatsapp-mcp/issues/133)
* WHATSAPP_STORE_DIR — store location no longer depends on the working directory ([#83](https://github.com/Tauri-EPO/whatsapp-mcp/issues/83)) ([21bd0a2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/21bd0a2864f4b56a13b93e73a4f037ef19912f15)), closes [#51](https://github.com/Tauri-EPO/whatsapp-mcp/issues/51)


### Bug fixes

* **bridge:** archive view-once media instead of dropping it ([#77](https://github.com/Tauri-EPO/whatsapp-mcp/issues/77)) ([2e0bbac](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2e0bbacf1a07d42a04aa821a9a73f580f8572a10)), closes [#67](https://github.com/Tauri-EPO/whatsapp-mcp/issues/67)
* **bridge:** attribute history-sync group messages to the participant ([#36](https://github.com/Tauri-EPO/whatsapp-mcp/issues/36)) ([f7ae835](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f7ae83541029c2dba324547cc353f6b81c8d372b)), closes [#12](https://github.com/Tauri-EPO/whatsapp-mcp/issues/12)
* **bridge:** authenticate outbound webhook POSTs ([3e8b919](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3e8b919290310fbaedfe9bcfa29f03f8336cd1e2))
* **bridge:** auto-download runs after StoreMessage to avoid lookup race ([#41](https://github.com/Tauri-EPO/whatsapp-mcp/issues/41)) ([6a711b7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6a711b72740b44715c0c7e94ac4c432ee533ff32))
* **bridge:** bump whatsmeow for client compatibility ([#182](https://github.com/Tauri-EPO/whatsapp-mcp/issues/182)) ([544e9e7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/544e9e737e980cf652794262fb0f3957e5c10fa9))
* **bridge:** bump whatsmeow so WhatsApp accepts new device pairing ([#128](https://github.com/Tauri-EPO/whatsapp-mcp/issues/128)) ([c5cc5c7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c5cc5c78dcdc64ded482bf451507a785f5afbed6))
* **bridge:** cached documents keep the sender's extension; legacy names still served ([#200](https://github.com/Tauri-EPO/whatsapp-mcp/issues/200)) ([1f4a7b1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1f4a7b12f5528a111325cda02c84c951d3012119)), closes [#187](https://github.com/Tauri-EPO/whatsapp-mcp/issues/187)
* **bridge:** document filename leaked the sender's absolute path ([#1](https://github.com/Tauri-EPO/whatsapp-mcp/issues/1)) ([4456832](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4456832b6a4fc2f53e3a354a5f87f10bbdf43527))
* **bridge:** every SQLite handle uses WAL and a busy timeout ([#167](https://github.com/Tauri-EPO/whatsapp-mcp/issues/167)) ([9119569](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9119569e00c02bda2d2731c158119f6a6fbbd02b))
* **bridge:** exit on LoggedOut / ClientOutdated so the supervisor re-pairs ([#141](https://github.com/Tauri-EPO/whatsapp-mcp/issues/141)) ([626ad9b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/626ad9b62582cf406c98daec9dcb0fccffa98917)), closes [#100](https://github.com/Tauri-EPO/whatsapp-mcp/issues/100)
* **bridge:** extract text from Template, Button, Interactive, and List messages ([#134](https://github.com/Tauri-EPO/whatsapp-mcp/issues/134)) ([a76645a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a76645ae8ca5a80e3e388fd62751c45a3a23933d))
* **bridge:** fall back to local whatsmeow_contacts for chat name resolution ([#135](https://github.com/Tauri-EPO/whatsapp-mcp/issues/135)) ([839d069](https://github.com/Tauri-EPO/whatsapp-mcp/commit/839d069ec95902a433882cf75cc5d26e3710686e))
* **bridge:** forward native WhatsApp activation metadata ([#173](https://github.com/Tauri-EPO/whatsapp-mcp/issues/173)) ([b823a9e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b823a9e282356c734a9ae3d36291a76a46102603))
* **bridge:** handle ProtocolMessage_REVOKE (delete-for-everyone) events ([#99](https://github.com/Tauri-EPO/whatsapp-mcp/issues/99)) ([ab08698](https://github.com/Tauri-EPO/whatsapp-mcp/commit/ab08698eb56f19d6b360b5c452fcab280d3d33cd))
* **bridge:** handle StreamReplaced event to recover from session conflicts ([#27](https://github.com/Tauri-EPO/whatsapp-mcp/issues/27)) ([27a4b5c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/27a4b5c42a85438ab806cf27ab5032f830fdb433))
* **bridge:** include message ID in media filenames to prevent same-second collisions ([#40](https://github.com/Tauri-EPO/whatsapp-mcp/issues/40)) ([02ce549](https://github.com/Tauri-EPO/whatsapp-mcp/commit/02ce5494f72e0ada65d6e21e2f7990aa6170d0c5))
* **bridge:** keep CDN auth tokens in directPath to fix 403 media downloads ([#132](https://github.com/Tauri-EPO/whatsapp-mcp/issues/132)) ([4e354af](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4e354afde7321dbd4875ed1a870539e05ef1443d))
* **bridge:** log send caller identity ([#96](https://github.com/Tauri-EPO/whatsapp-mcp/issues/96)) ([1979b73](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1979b732d4c6a8ed77e44a91d36a812ff3b4c311))
* **bridge:** normalise quoted-reply participant JID (bare numbers, LID groups) ([#37](https://github.com/Tauri-EPO/whatsapp-mcp/issues/37)) ([16cadf9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/16cadf9112297322e645161d809ac516550798d8)), closes [#13](https://github.com/Tauri-EPO/whatsapp-mcp/issues/13)
* **bridge:** ordered shutdown ([#146](https://github.com/Tauri-EPO/whatsapp-mcp/issues/146)) ([83de29d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/83de29d7081ec6f28bec2e52b58a3df4bee50d3d)), closes [#105](https://github.com/Tauri-EPO/whatsapp-mcp/issues/105)
* **bridge:** pass message store when sending messages ([#91](https://github.com/Tauri-EPO/whatsapp-mcp/issues/91)) ([c86b1b2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c86b1b210bb1902a683a9e0c443dbe01316c29b7))
* **bridge:** persist shared contact cards (vCards) as searchable text ([#3](https://github.com/Tauri-EPO/whatsapp-mcp/issues/3)) ([28cf259](https://github.com/Tauri-EPO/whatsapp-mcp/commit/28cf25956d92358f7c3ddbdf2af479253137e3d0))
* **bridge:** preserve message ID in text webhooks ([#2](https://github.com/Tauri-EPO/whatsapp-mcp/issues/2)) ([da8b323](https://github.com/Tauri-EPO/whatsapp-mcp/commit/da8b323d428a6ccf2d628d14f62128bb73a6909d))
* **bridge:** preserve original timestamp on retry-redelivered messages ([#149](https://github.com/Tauri-EPO/whatsapp-mcp/issues/149)) ([45e674e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/45e674ef0667303a690bc82de0d8bbc61f4dfd40))
* **bridge:** QR pairing retries immediately on a timeout event ([#147](https://github.com/Tauri-EPO/whatsapp-mcp/issues/147)) ([0bacb06](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0bacb06cac67dcce868844549e628a627314f5ea)), closes [#106](https://github.com/Tauri-EPO/whatsapp-mcp/issues/106)
* **bridge:** redraw the pairing QR code on every whatsmeow rotation ([#34](https://github.com/Tauri-EPO/whatsapp-mcp/issues/34)) ([2f31fd0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2f31fd0f2ffa761bd9f853d2d6a9eb13dc8771cf)), closes [#14](https://github.com/Tauri-EPO/whatsapp-mcp/issues/14)
* **bridge:** resolve [@lid](https://github.com/lid) sender to phone JID in webhook payload ([#56](https://github.com/Tauri-EPO/whatsapp-mcp/issues/56)) ([0a36db4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0a36db4c70a2ed423ffe75e764e0d33092b67717))
* **bridge:** set FileName and detect MIME for document sends ([#95](https://github.com/Tauri-EPO/whatsapp-mcp/issues/95)) ([28aa25c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/28aa25c77d3ba5e97dc65c47216f57b39e926414))
* **bridge:** surface image/video/document captions in extractTextContent ([#42](https://github.com/Tauri-EPO/whatsapp-mcp/issues/42)) ([33ef0c0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/33ef0c057ad47b364f50eba35b074d04a0bd64e1))
* **ci:** make dependabot auto-approve non-fatal ([#65](https://github.com/Tauri-EPO/whatsapp-mcp/issues/65)) ([b671e82](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b671e827d2f728f24b5037b525c27694dc6b428f))
* **compose:** recreate mcp/whisper whenever the bridge is recreated ([#143](https://github.com/Tauri-EPO/whatsapp-mcp/issues/143)) ([7b909b8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7b909b89cc2a57fee5bec02846d827da803b4de5)), closes [#102](https://github.com/Tauri-EPO/whatsapp-mcp/issues/102)
* **compose:** start mcp/whisper only after the bridge is healthy ([#95](https://github.com/Tauri-EPO/whatsapp-mcp/issues/95)) ([0e1cb9c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0e1cb9ccfe4c052e4a3d1ae9062867ce880fadb7))
* **deps:** preserve Intel macOS cryptography installs ([#188](https://github.com/Tauri-EPO/whatsapp-mcp/issues/188)) ([cc43c7b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cc43c7b02d0c385cbebedac84dbb4b40103e1fa2))
* enable stricter Go linting (errcheck, unused, ineffassign) ([dc1e7fa](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dc1e7fa05bf3d879d63177b79c4f9b0d1209dc51))
* **env:** ship .env.example with webhooks off ([#142](https://github.com/Tauri-EPO/whatsapp-mcp/issues/142)) ([44c75e9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/44c75e9ab8d1201ddf77ce93bcc10ad44fcd028e)), closes [#101](https://github.com/Tauri-EPO/whatsapp-mcp/issues/101)
* escape monitor-script shell vars in launchd installer ([#130](https://github.com/Tauri-EPO/whatsapp-mcp/issues/130)) ([a3fcaf9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a3fcaf94fa31a5824a4b16677586fc71a6556935))
* exit orphaned stdio MCP servers on parent death ([#177](https://github.com/Tauri-EPO/whatsapp-mcp/issues/177)) ([a6869f4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a6869f4fb4c2549efa7317872f1dfa7a553dc67a))
* harden read-state observe/act after [#155](https://github.com/Tauri-EPO/whatsapp-mcp/issues/155) and [#201](https://github.com/Tauri-EPO/whatsapp-mcp/issues/201) ([#203](https://github.com/Tauri-EPO/whatsapp-mcp/issues/203)) ([c3fbd45](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c3fbd45d6aec4f3a7668f814634910e4ddd3fcd4))
* **mcp:** cap list_messages context windows and total rows ([#151](https://github.com/Tauri-EPO/whatsapp-mcp/issues/151)) ([252c3f7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/252c3f75d6327db23f8f80115777908eb858b96b))
* **mcp:** deduplicate contact chat results ([0da7399](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0da7399b5ad04b1972a16ceae7abd5fcab4a63a3))
* **mcp:** ffmpeg conversions run with a timeout ([#145](https://github.com/Tauri-EPO/whatsapp-mcp/issues/145)) ([8b8a0dc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8b8a0dc6f852db992bdcede51d8cc5b8dde9e4b2)), closes [#104](https://github.com/Tauri-EPO/whatsapp-mcp/issues/104)
* **mcp:** honour WHATSAPP_MCP_HOST for DNS-rebinding allow-list (421 on non-loopback Host) ([#20](https://github.com/Tauri-EPO/whatsapp-mcp/issues/20)) ([0716add](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0716addca3b535bcbba7d6285dd39f9dcb8aba5b))
* **mcp:** log diagnostics to stderr instead of print() (stdio-safe) ([#66](https://github.com/Tauri-EPO/whatsapp-mcp/issues/66)) ([2a5ab5b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2a5ab5bebaa0fa6a0b49c88413f77190b3f46eb2)), closes [#43](https://github.com/Tauri-EPO/whatsapp-mcp/issues/43)
* **mcp:** match messages by both phone number and LID via whatsmeow_lid_map ([#43](https://github.com/Tauri-EPO/whatsapp-mcp/issues/43)) ([7c4f129](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7c4f1296e52b065ea6917d2800c081fe3f4debe4))
* **mcp:** resolve bare numeric LIDs ([#97](https://github.com/Tauri-EPO/whatsapp-mcp/issues/97)) ([a8779ab](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a8779abdccece147cef832166c684086043e808a))
* **mcp:** resolve bridge token from whatsmeow db path ([5926173](https://github.com/Tauri-EPO/whatsapp-mcp/commit/592617391fdfc67f1a44a5471cfed5bcad2cb43f)), closes [#142](https://github.com/Tauri-EPO/whatsapp-mcp/issues/142)
* **mcp:** resolve contacts via whatsmeow store with LID → phone fallback ([#30](https://github.com/Tauri-EPO/whatsapp-mcp/issues/30)) ([0c846a4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0c846a40ecc8ef3408693a9c0180491e173ba10d))
* **mcp:** serialize message context result ([af0aed6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/af0aed6d3a8817ec6f20de34722b5dc482a113f1))
* **mcp:** timeout and connection retry on every bridge REST call ([#144](https://github.com/Tauri-EPO/whatsapp-mcp/issues/144)) ([7489c06](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7489c068dc571417188eec9a0d7b076737c4685b)), closes [#103](https://github.com/Tauri-EPO/whatsapp-mcp/issues/103)
* migrate legacy [@lid](https://github.com/lid) chat rows to phone JIDs ([#13](https://github.com/Tauri-EPO/whatsapp-mcp/issues/13)) ([e838d31](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e838d31fdd7321479a2413206cf6e5f339c67a66))
* pin anyio&lt;4.9 to avoid cancel scope regression ([#44](https://github.com/Tauri-EPO/whatsapp-mcp/issues/44)) ([21a85b7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/21a85b776218b1872510f65aecc1766152ccfef6))
* read WHATSAPP_BRIDGE_PORT env var for REST API port ([#9](https://github.com/Tauri-EPO/whatsapp-mcp/issues/9)) ([1ae13c5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1ae13c5cfd9d6dc0b7393fa493eb092162579001))
* remove version property for golangci-lint v1.x compatibility ([c4fd9c1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c4fd9c1dfcc5897b1a9856884e507ce6de56e4fc))
* resolve LID contacts in get_contact ([#7](https://github.com/Tauri-EPO/whatsapp-mcp/issues/7)) ([a1503e6](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a1503e64ceb61ee15cfb1e8a52d9be7561fa79a7))
* resolve LID JIDs to phone-based JIDs for consistent chat storage ([#12](https://github.com/Tauri-EPO/whatsapp-mcp/issues/12)) ([466a403](https://github.com/Tauri-EPO/whatsapp-mcp/commit/466a4032e449cd15d82ae8691079f128a3781525))
* resolve phone number JIDs to LIDs before sending ([#8](https://github.com/Tauri-EPO/whatsapp-mcp/issues/8)) ([6cdfe2a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6cdfe2a8069b84cb7b6414c5817f24d857c3a957))
* security hardening for LAN exposure and Unicode search ([#55](https://github.com/Tauri-EPO/whatsapp-mcp/issues/55)) ([05e639b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/05e639ba8560c0a1475a45f9ae5ecd928058e4fa))
* send and track disappearing-message settings correctly ([#82](https://github.com/Tauri-EPO/whatsapp-mcp/issues/82)) ([e07bd23](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e07bd2320d8466d02d42cafdf5aaed859948ff8e))
* **server:** list_chats/get_chat error when include_last_message=False ([#79](https://github.com/Tauri-EPO/whatsapp-mcp/issues/79)) ([6cfdb2b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6cfdb2bda891dd7de3f359effded7b575fbaaf79))


### Performance

* **bridge:** cache chat names, no group-info fetch during history sync, drop reflection ([#72](https://github.com/Tauri-EPO/whatsapp-mcp/issues/72)) ([d7acd0f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d7acd0fe3c3ab49265418fd41fecf60c6e16dcf8)), closes [#46](https://github.com/Tauri-EPO/whatsapp-mcp/issues/46)
* **bridge:** chat name cache with TTL, pruning and group-rename updates ([#153](https://github.com/Tauri-EPO/whatsapp-mcp/issues/153)) ([7fdd004](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7fdd0044ba1bb39e1135d361873f3d11d41dee1a)), closes [#114](https://github.com/Tauri-EPO/whatsapp-mcp/issues/114)
* **bridge:** history sync writes one transaction per conversation ([#150](https://github.com/Tauri-EPO/whatsapp-mcp/issues/150)) ([6f7c2a9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/6f7c2a9dc6fad3cd66b96a665c03701117d3caf5)), closes [#109](https://github.com/Tauri-EPO/whatsapp-mcp/issues/109)
* **bridge:** index messages(chat_jid) to speed up LID migration ([#144](https://github.com/Tauri-EPO/whatsapp-mcp/issues/144)) ([609ddc2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/609ddc2056406dc40d226c4fd4ecded92693dc08))
* **bridge:** stream media downloads to disk; cap auto-download size ([#154](https://github.com/Tauri-EPO/whatsapp-mcp/issues/154)) ([9b3c5a2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9b3c5a24082424043bd1cbd50dbe904924ebf047)), closes [#112](https://github.com/Tauri-EPO/whatsapp-mcp/issues/112)
* **mcp:** cache sender names, exact-match lookup, one whatsapp.db handle ([#149](https://github.com/Tauri-EPO/whatsapp-mcp/issues/149)) ([5eba2bd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5eba2bd735cda15ad8d0772a6adde39638a5be28)), closes [#107](https://github.com/Tauri-EPO/whatsapp-mcp/issues/107)
* **mcp:** fetch list_messages context in one query, dedupe per chat ([#75](https://github.com/Tauri-EPO/whatsapp-mcp/issues/75)) ([edfd73c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/edfd73cfc2dbe6185d095c6346a8804c9a9b4cb6)), closes [#45](https://github.com/Tauri-EPO/whatsapp-mcp/issues/45)
* **mcp:** memoise schema probes; exact direct-chat lookup ([#152](https://github.com/Tauri-EPO/whatsapp-mcp/issues/152)) ([07c4651](https://github.com/Tauri-EPO/whatsapp-mcp/commit/07c46519f6c4207b896451e6342e9b05f0b1b93e)), closes [#113](https://github.com/Tauri-EPO/whatsapp-mcp/issues/113)
* SQLite WAL + busy timeout, indexed (id, chat_jid) message-context lookup ([#35](https://github.com/Tauri-EPO/whatsapp-mcp/issues/35)) ([a8f54f4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a8f54f4b584770f957bf5ecd62764d90d00e98d0)), closes [#18](https://github.com/Tauri-EPO/whatsapp-mcp/issues/18)
* **store:** index messages.file_sha256 for media inventory and notes ([#194](https://github.com/Tauri-EPO/whatsapp-mcp/issues/194)) ([d866868](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d86686867539334b1a0591170b76108b5b58a859)), closes [#188](https://github.com/Tauri-EPO/whatsapp-mcp/issues/188)
* **store:** indexes for the queries the MCP server runs ([#148](https://github.com/Tauri-EPO/whatsapp-mcp/issues/148)) ([0577e85](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0577e857d42ad8649e45816cfad09455ece75687)), closes [#108](https://github.com/Tauri-EPO/whatsapp-mcp/issues/108)


### Refactoring

* **bridge:** Bridge struct replaces policy/decrypter/downloader/forward-self globals ([#80](https://github.com/Tauri-EPO/whatsapp-mcp/issues/80)) ([f29189e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f29189efa7c0e90571c2f8784bf6fc4995e3e995)), closes [#47](https://github.com/Tauri-EPO/whatsapp-mcp/issues/47)
* **bridge:** handlers pass the request context to WhatsApp calls ([#166](https://github.com/Tauri-EPO/whatsapp-mcp/issues/166)) ([7366695](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7366695cca840751e1412d41c8f0b7af9e39af68)), closes [#125](https://github.com/Tauri-EPO/whatsapp-mcp/issues/125)
* **bridge:** move webhook sender, timestamp registry and media-retry hub onto Bridge ([#81](https://github.com/Tauri-EPO/whatsapp-mcp/issues/81)) ([f0695cd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f0695cd292884088a646b8416cbd92dc3fd1e723)), closes [#47](https://github.com/Tauri-EPO/whatsapp-mcp/issues/47)
* **bridge:** one extractMessage/persistMessage for live and history paths ([#163](https://github.com/Tauri-EPO/whatsapp-mcp/issues/163)) ([865802b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/865802b98de2a2e37c12a353e2159fe9ddaa97c6)), closes [#122](https://github.com/Tauri-EPO/whatsapp-mcp/issues/122)
* **bridge:** resolve configuration once; Bridge fields on the hot paths ([#165](https://github.com/Tauri-EPO/whatsapp-mcp/issues/165)) ([5cde26c](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5cde26cf0fbbae1fb6bf18af2dc17ee2c74249fd)), closes [#124](https://github.com/Tauri-EPO/whatsapp-mcp/issues/124)
* **bridge:** route all bridge output through one leveled logger ([#89](https://github.com/Tauri-EPO/whatsapp-mcp/issues/89)) ([859cb0b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/859cb0b14e4c40a48e2ec78779e68d32d841a0fc)), closes [#54](https://github.com/Tauri-EPO/whatsapp-mcp/issues/54)
* **bridge:** route every connection check through Bridge.Connected; drop min() ([#197](https://github.com/Tauri-EPO/whatsapp-mcp/issues/197)) ([a5a74e0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a5a74e0791934ea84a5b10cf776678117eacf94c)), closes [#191](https://github.com/Tauri-EPO/whatsapp-mcp/issues/191)
* **bridge:** share recipient JID resolution ([#90](https://github.com/Tauri-EPO/whatsapp-mcp/issues/90)) ([94e6ee9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/94e6ee99e9773f269800a296a2be11bafff5f88a))
* **bridge:** split main.go into files by responsibility ([#93](https://github.com/Tauri-EPO/whatsapp-mcp/issues/93)) ([3d4fe57](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3d4fe570ad01370c99b4b3d4e2183efe5f760771))
* **bridge:** split newRESTMux, JSON errors everywhere, method middleware, request log ([#164](https://github.com/Tauri-EPO/whatsapp-mcp/issues/164)) ([54247a4](https://github.com/Tauri-EPO/whatsapp-mcp/commit/54247a4ebe37ac3c207d69c0fdbd3d8faec40605)), closes [#123](https://github.com/Tauri-EPO/whatsapp-mcp/issues/123)
* **mcp:** bridge and whisper clients on httpx, drop requests ([#198](https://github.com/Tauri-EPO/whatsapp-mcp/issues/198)) ([cfd1224](https://github.com/Tauri-EPO/whatsapp-mcp/commit/cfd1224eebf989cddd6a73ed6698d6cf1b0bc837)), closes [#192](https://github.com/Tauri-EPO/whatsapp-mcp/issues/192)
* **mcp:** one column list and one row→Message mapper ([#68](https://github.com/Tauri-EPO/whatsapp-mcp/issues/68)) ([07c5e84](https://github.com/Tauri-EPO/whatsapp-mcp/commit/07c5e84b27df4b5df75792a614589deb57963013)), closes [#50](https://github.com/Tauri-EPO/whatsapp-mcp/issues/50)
* target_message_id for reactions and poll votes (stop overloading filename) ([#82](https://github.com/Tauri-EPO/whatsapp-mcp/issues/82)) ([53e0085](https://github.com/Tauri-EPO/whatsapp-mcp/commit/53e0085795b3425746e1b3fc64a876bd060a3d48)), closes [#49](https://github.com/Tauri-EPO/whatsapp-mcp/issues/49)


### Documentation

* add contributors section and updating instructions to README ([#67](https://github.com/Tauri-EPO/whatsapp-mcp/issues/67)) ([f6fa977](https://github.com/Tauri-EPO/whatsapp-mcp/commit/f6fa9775992cdb7c347a101baa8d3eef4d684a7b))
* add ROADMAP, AGENTS, CONTRIBUTING, CODEOWNERS, issue/PR templates ([#47](https://github.com/Tauri-EPO/whatsapp-mcp/issues/47)) ([985f8d8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/985f8d8d22dcbfebda900768aaf8ed9c79d4e6f7))
* add Windows compatibility instructions to README ([118b136](https://github.com/Tauri-EPO/whatsapp-mcp/commit/118b136619a663342aa037201314a696273242c0))
* **agents:** point the routine at epics [#138](https://github.com/Tauri-EPO/whatsapp-mcp/issues/138) and [#99](https://github.com/Tauri-EPO/whatsapp-mcp/issues/99) ([#139](https://github.com/Tauri-EPO/whatsapp-mcp/issues/139)) ([8415097](https://github.com/Tauri-EPO/whatsapp-mcp/commit/84150978eb30aba283fe7c7f36a5d0c7c567482e))
* backup and restore recipe with scripts/backup.sh ([#179](https://github.com/Tauri-EPO/whatsapp-mcp/issues/179)) ([a16faed](https://github.com/Tauri-EPO/whatsapp-mcp/commit/a16faedbc8af1ab719f1a4690a771d7ec5c30db8)), closes [#135](https://github.com/Tauri-EPO/whatsapp-mcp/issues/135)
* describe the fork's goal, differences and principles in README and AGENTS.md ([#32](https://github.com/Tauri-EPO/whatsapp-mcp/issues/32)) ([2eaec59](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2eaec59d775560ae0e0a99ff9ada916af30e1697))
* document WHATSMEOW_DB_PATH env var ([#51](https://github.com/Tauri-EPO/whatsapp-mcp/issues/51)) ([558c392](https://github.com/Tauri-EPO/whatsapp-mcp/commit/558c392ca35126cf3b9e73424e1014c603758bd5))
* hard-fork policy, agent routine and structured AGENTS.md ([#65](https://github.com/Tauri-EPO/whatsapp-mcp/issues/65)) ([3e800a0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/3e800a0447b9c1e63b67615b5d1ac7776f359cfb))
* make AGENTS.md canonical and fix FORWARD_SELF default ([#127](https://github.com/Tauri-EPO/whatsapp-mcp/issues/127)) ([d31fa06](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d31fa060cf9fb4a65b8ce0f25744492c1659d72b))
* README as a landing page; technical reference moves to docs/ ([#140](https://github.com/Tauri-EPO/whatsapp-mcp/issues/140)) ([155eb50](https://github.com/Tauri-EPO/whatsapp-mcp/commit/155eb5024dbf38af06be28b814d701e76e871a29))
* README, AGENTS.md, .env.example, docs/DOCKER.md (Funnel step 1). ([7662dad](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7662dad6583928bfb20d615b158edbde20d424ea))
* **readme:** add demo video overview ([#122](https://github.com/Tauri-EPO/whatsapp-mcp/issues/122)) ([645a7e5](https://github.com/Tauri-EPO/whatsapp-mcp/commit/645a7e5a46c7511f030cd5ef20f658eb8faca844))
* **readme:** document app state recovery ([#117](https://github.com/Tauri-EPO/whatsapp-mcp/issues/117)) ([b2cf46b](https://github.com/Tauri-EPO/whatsapp-mcp/commit/b2cf46bc3bc04b46df7886c8af0bd824b6e3fe9e))
* **readme:** refresh the fork comparison table and feature list ([#94](https://github.com/Tauri-EPO/whatsapp-mcp/issues/94)) ([5519025](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5519025797d5cc4578675f08a644e5769eaae25a))
* update README.md ([4dc00bd](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4dc00bda550db00d92daa9a237809b09c7686071))
* update remaining "go run main.go" references to "go run ." ([#50](https://github.com/Tauri-EPO/whatsapp-mcp/issues/50)) ([de75e53](https://github.com/Tauri-EPO/whatsapp-mcp/commit/de75e53467ba657fb166fda64ad23d8b5cbb9801))
* Update SECURITY.md with enhanced security policy ([#78](https://github.com/Tauri-EPO/whatsapp-mcp/issues/78)) ([8cfaee2](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8cfaee22c4b4371e0634db50a898017a43fabddd))
* update to VGP standards with mermaid diagrams ([c7baf8a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/c7baf8a24329f680777d1ad5aad5f364a7e8feae))
* upstream harvest script and marks ([#74](https://github.com/Tauri-EPO/whatsapp-mcp/issues/74)) ([2e102b9](https://github.com/Tauri-EPO/whatsapp-mcp/commit/2e102b97479d2ea86bb1d2963693f88c97ad4eee)), closes [#62](https://github.com/Tauri-EPO/whatsapp-mcp/issues/62)


### CI and images

* adapt workflows to the fork (no auto-release, no dependabot auto-merge) ([#27](https://github.com/Tauri-EPO/whatsapp-mcp/issues/27)) ([0da7359](https://github.com/Tauri-EPO/whatsapp-mcp/commit/0da73595157fbbab4173ab53c94bfb06dc4c85cb))
* add manual dispatch and fix golangci-lint compatibility ([#11](https://github.com/Tauri-EPO/whatsapp-mcp/issues/11)) ([29bb539](https://github.com/Tauri-EPO/whatsapp-mcp/commit/29bb5395130b010bd8cefed4cd882cec8832761d))
* automatic semantic releases with release-please; vX.Y.Z and latest images ([#210](https://github.com/Tauri-EPO/whatsapp-mcp/issues/210)) ([de3b1e8](https://github.com/Tauri-EPO/whatsapp-mcp/commit/de3b1e871bc4a0c967daffe1030996f84337fe90)), closes [#209](https://github.com/Tauri-EPO/whatsapp-mcp/issues/209)
* build both Docker images and smoke-test them on every PR ([#73](https://github.com/Tauri-EPO/whatsapp-mcp/issues/73)) ([5ea363e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5ea363ec322d8d63da6ff9a6c4636c3059e4c526)), closes [#52](https://github.com/Tauri-EPO/whatsapp-mcp/issues/52)
* bump Go toolchain to 1.25 across workflows ([#46](https://github.com/Tauri-EPO/whatsapp-mcp/issues/46)) ([d1fc229](https://github.com/Tauri-EPO/whatsapp-mcp/commit/d1fc229eb56d4f2625f7d63124e2f0aab31fe79d))
* cancel superseded runs, one CodeQL run per PR, merged jobs, arm64 build ([#174](https://github.com/Tauri-EPO/whatsapp-mcp/issues/174)) ([9693df0](https://github.com/Tauri-EPO/whatsapp-mcp/commit/9693df06893609086800b29d4a6a726ea787bab8))
* delegate Dependabot auto-merge to org reusable workflow ([#69](https://github.com/Tauri-EPO/whatsapp-mcp/issues/69)) ([640cd72](https://github.com/Tauri-EPO/whatsapp-mcp/commit/640cd7211326eee92e50162876bbdfb5c3248481))
* enable staticcheck, gosec and misspell; fix what they found ([#87](https://github.com/Tauri-EPO/whatsapp-mcp/issues/87)) ([12ff3a7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/12ff3a70772acc7c07dd53d513b067bfc8439c5f))
* **mcp:** pyright in basic mode for the Python server ([#208](https://github.com/Tauri-EPO/whatsapp-mcp/issues/208)) ([1556127](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1556127e7de010d6953db100142c1ded04c329af)), closes [#204](https://github.com/Tauri-EPO/whatsapp-mcp/issues/204)
* modernize linting and add release workflow for first fork release ([#14](https://github.com/Tauri-EPO/whatsapp-mcp/issues/14)) ([e476e68](https://github.com/Tauri-EPO/whatsapp-mcp/commit/e476e682665b0e11d3426124a86ad5501ec18a2b))
* provenance and SBOM on published images, Trivy scan in security.yml ([#207](https://github.com/Tauri-EPO/whatsapp-mcp/issues/207)) ([5ae10e7](https://github.com/Tauri-EPO/whatsapp-mcp/commit/5ae10e7a04206c7256451c0ec0314549faa04c05))
* publish bridge and MCP images to GHCR on push to main ([#199](https://github.com/Tauri-EPO/whatsapp-mcp/issues/199)) ([7e7e5d3](https://github.com/Tauri-EPO/whatsapp-mcp/commit/7e7e5d311def2a69b370e7b509ef9e5e33a05b2f)), closes [#193](https://github.com/Tauri-EPO/whatsapp-mcp/issues/193)
* support merge queue checks ([#174](https://github.com/Tauri-EPO/whatsapp-mcp/issues/174)) ([95081fc](https://github.com/Tauri-EPO/whatsapp-mcp/commit/95081fc6a828563bc347a8a5cd41825ef4ea4a63))


### Tests

* **bridge:** cover content.go extractors and the events.go dispatcher ([#182](https://github.com/Tauri-EPO/whatsapp-mcp/issues/182)) ([dc194fb](https://github.com/Tauri-EPO/whatsapp-mcp/commit/dc194fbb52d4d6b88ba2a7365585b2c653e9a1ba))
* **bridge:** cover downloadMedia and handleDownload ([#181](https://github.com/Tauri-EPO/whatsapp-mcp/issues/181)) ([4cea6c1](https://github.com/Tauri-EPO/whatsapp-mcp/commit/4cea6c1cdf9ed3747910319df0f993c08b703ebe))
* **bridge:** cover send.go builders, Ogg analysis and media classification ([#180](https://github.com/Tauri-EPO/whatsapp-mcp/issues/180)) ([8ce201d](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8ce201dcaf7ad444e05aaa1e8f6c8dceffae31d7))
* **bridge:** media file names agree between arrival and re-download in any TZ ([#205](https://github.com/Tauri-EPO/whatsapp-mcp/issues/205)) ([de4707f](https://github.com/Tauri-EPO/whatsapp-mcp/commit/de4707f4055eeead0b0b9876d4af6d499947da26)), closes [#201](https://github.com/Tauri-EPO/whatsapp-mcp/issues/201)
* **mcp:** cover search_contacts, the LID/name layer, audio.py and transcribe_audio ([#183](https://github.com/Tauri-EPO/whatsapp-mcp/issues/183)) ([8e0454a](https://github.com/Tauri-EPO/whatsapp-mcp/commit/8e0454acbaa20ded09ac4a5e74b670dedafad211)), closes [#137](https://github.com/Tauri-EPO/whatsapp-mcp/issues/137)
* **mcp:** every environment variable is documented in all four places ([#206](https://github.com/Tauri-EPO/whatsapp-mcp/issues/206)) ([1ff7b0e](https://github.com/Tauri-EPO/whatsapp-mcp/commit/1ff7b0e06ebb3550ef493d4df8208f782536d5bd)), closes [#202](https://github.com/Tauri-EPO/whatsapp-mcp/issues/202)
