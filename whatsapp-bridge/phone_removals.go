package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
)

type phoneRemovalKey struct{ kind, chat, id string }
type ownRemovalEntry struct {
	expiry, created   time.Time
	sending, observed bool
}

const ownRemovalTTL = 24 * time.Hour
const uncertainRemovalTTL = time.Hour
const ownRemovalCap = 512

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
		var keys []phoneRemovalKey
		for _, mutation := range patch.Mutations {
			if len(mutation.Index) < 2 {
				continue
			}
			chat, err := types.ParseJID(mutation.Index[1])
			if err != nil || chat.IsEmpty() {
				continue
			}
			chat = resolveUserJID(b.currentClient(), chat, types.EmptyJID)
			key := phoneRemovalKey{chat: chat.String()}
			switch mutation.Index[0] {
			case appstate.IndexDeleteChat:
				key.kind = "delete_chat"
			case appstate.IndexDeleteMessageForMe:
				if len(mutation.Index) < 3 {
					continue
				}
				key.kind = "delete_for_me"
				key.id = mutation.Index[2]
			default:
				continue
			}
			b.rememberOwnRemoval(key, time.Now(), true)
			keys = append(keys, key)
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
		if !entry.expiry.After(now) {
			delete(b.ownRemovals, k)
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
	if len(b.ownRemovals) >= ownRemovalCap {
		var oldest phoneRemovalKey
		var oldestCreated time.Time
		for k, entry := range b.ownRemovals {
			if oldestCreated.IsZero() || entry.created.Before(oldestCreated) {
				oldest, oldestCreated = k, entry.created
			}
		}
		delete(b.ownRemovals, oldest)
	}
	b.ownRemovals[key] = ownRemovalEntry{expiry: now.Add(ownRemovalTTL), created: now, sending: sending}
}

func (b *Bridge) removalEcho(key phoneRemovalKey, now time.Time, replay bool) bool {
	b.ownRemovalMu.Lock()
	defer b.ownRemovalMu.Unlock()
	b.pruneOwnRemovals(now)
	entry, found := b.ownRemovals[key]
	if !found {
		return false
	}
	if replay {
		delete(b.ownRemovals, key)
		return true
	}
	if entry.sending {
		if entry.observed {
			return false
		}
		entry.observed = true
		b.ownRemovals[key] = entry
	} else {
		delete(b.ownRemovals, key)
	}
	return true
}

func (b *Bridge) finishOwnRemoval(key phoneRemovalKey, sendErr error) {
	mayHaveApplied := !appStateDefinitelyNotApplied(sendErr)
	b.ownRemovalMu.Lock()
	entry, found := b.ownRemovals[key]
	if !mayHaveApplied || entry.observed {
		delete(b.ownRemovals, key)
	} else if found {
		entry.sending = false
		if !appStateAccepted(sendErr) {
			entry.expiry = time.Now().Add(uncertainRemovalTTL)
		}
		b.ownRemovals[key] = entry
	}
	b.ownRemovalMu.Unlock()
	// A conflicting phone mutation can arrive while a refused patch is sending.
	// Without confirmed acceptance, publish the deferred observation once: a
	// removal was observed even though its origin cannot be proved.
	if !appStateAccepted(sendErr) && found && entry.observed {
		chat, _ := types.ParseJID(key.chat)
		b.recordPhoneRemoval(key.kind, chat, key.id, false)
	}
}

// Phone removals are observations only: retaining archive rows is intentional.
func (b *Bridge) recordPhoneRemoval(kind string, chat types.JID, id string, fullSync bool) {
	if chat.IsEmpty() {
		return
	}
	if fullSync {
		canonical := resolveUserJID(b.currentClient(), chat, types.EmptyJID)
		b.removalEcho(phoneRemovalKey{kind, canonical.String(), id}, time.Now(), true)
		if kind == "delete_for_me" {
			b.Log.Debugf("Phone removal replay: kind=%s chat=%s message_id=%s", kind, chat, id)
		} else {
			b.Log.Debugf("Phone removal replay: kind=%s chat=%s", kind, chat)
		}
		return
	}
	chat = resolveUserJID(b.currentClient(), chat, types.EmptyJID)
	if b.removalEcho(phoneRemovalKey{kind, chat.String(), id}, time.Now(), false) {
		return
	}
	if kind == "delete_for_me" {
		b.Log.Debugf("Phone removal: kind=%s chat=%s message_id=%s", kind, chat, id)
	} else {
		b.Log.Infof("Phone removal: kind=%s chat=%s", kind, chat)
	}
	if b.metrics != nil {
		switch kind {
		case "delete_for_me":
			b.metrics.phoneDeleteForMe.Add(1)
		case "delete_chat":
			b.metrics.phoneDeleteChat.Add(1)
		case "clear_chat":
			b.metrics.phoneClearChat.Add(1)
		}
	}
}
