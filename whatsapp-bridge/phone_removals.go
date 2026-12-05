package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
)

type phoneRemovalKey struct{ kind, chat, id string }

const ownRemovalTTL = 2 * time.Minute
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
			b.removalEcho(key, time.Now(), true)
			keys = append(keys, key)
		}
		err := b.SendAppState(ctx, patch)
		if !appStateAccepted(err) {
			for _, key := range keys {
				b.removalEcho(key, time.Now(), false)
			}
		}
		return err
	})
}

func (b *Bridge) removalEcho(key phoneRemovalKey, now time.Time, remember bool) bool {
	b.ownRemovalMu.Lock()
	defer b.ownRemovalMu.Unlock()
	for k, expiry := range b.ownRemovals {
		if !expiry.After(now) {
			delete(b.ownRemovals, k)
		}
	}
	if !remember {
		_, found := b.ownRemovals[key]
		delete(b.ownRemovals, key)
		return found
	}
	if b.ownRemovals == nil {
		b.ownRemovals = make(map[phoneRemovalKey]time.Time)
	}
	if len(b.ownRemovals) >= ownRemovalCap {
		var oldest phoneRemovalKey
		var expiry time.Time
		for k, at := range b.ownRemovals {
			if expiry.IsZero() || at.Before(expiry) {
				oldest, expiry = k, at
			}
		}
		delete(b.ownRemovals, oldest)
	}
	b.ownRemovals[key] = now.Add(ownRemovalTTL)
	return false
}

// Phone removals are observations only: retaining archive rows is intentional.
func (b *Bridge) recordPhoneRemoval(kind string, chat types.JID, id string, fullSync bool) {
	if chat.IsEmpty() {
		return
	}
	if fullSync {
		b.Log.Debugf("Phone removal replay: kind=%s chat=%s", kind, chat)
		return
	}
	chat = resolveUserJID(b.currentClient(), chat, types.EmptyJID)
	if b.removalEcho(phoneRemovalKey{kind, chat.String(), id}, time.Now(), false) {
		return
	}
	b.Log.Infof("Phone removal: kind=%s chat=%s", kind, chat)
	if id != "" {
		b.Log.Debugf("Phone removal: kind=%s chat=%s message_id=%s", kind, chat, id)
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
