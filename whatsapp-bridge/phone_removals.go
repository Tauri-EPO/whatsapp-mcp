package main

import "go.mau.fi/whatsmeow/types"

// Phone removals are observations only: retaining archive rows is intentional.
func (b *Bridge) recordPhoneRemoval(kind string, chat types.JID, id string, fullSync bool) {
	if chat.IsEmpty() { return }
	chat = resolveLIDChat(b.currentClient(), chat.ToNonAD(), types.EmptyJID, types.EmptyJID, false)
	if fullSync {
		b.Log.Debugf("Phone removal replay: kind=%s chat=%s", kind, chat)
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
