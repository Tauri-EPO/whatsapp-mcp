package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestUndecryptableConversationScope(t *testing.T) {
	for _, chat := range []string{"status@broadcast", "123456789@broadcast", "123456789@newsletter", "5511999999999@s.whatsapp.net", "123456789@lid", "120363000000000001@g.us"} {
		t.Run(chat,func(t *testing.T) {
			b:=testBridge(t,newTestClient(&mockLIDStore{}),newTestMessageStore(t),installRecordingLogger(t))
			jid,err:=types.ParseJID(chat); if err!=nil {t.Fatal(err)}
			b.handleUndecryptable(&events.UndecryptableMessage{Info:types.MessageInfo{MessageSource:types.MessageSource{Chat:jid,Sender:jid},ID:"scope",Timestamp:time.Now()}})
			want:=undecryptableConversation(jid)
			if b.isUndecryptable(chat,"scope")!=want {t.Fatal("marker scope")}
			b.undecryptableRequests.mu.Lock(); queued:=len(b.undecryptableRequests.jobs)>0; b.undecryptableRequests.mu.Unlock()
			if queued!=want || b.metrics.undecryptable[2].Load()!=1 {t.Fatal("request or metric scope")}
		})
	}
}

func TestUndecryptableDeniedChatDoesNotQueue(t *testing.T) {
	b:=testBridge(t,newTestClient(&mockLIDStore{}),newTestMessageStore(t),installRecordingLogger(t))
	b.Policy=chatPolicyHandle{resolve:func()chatPolicy{return parseChatPolicy("120363000000000001@g.us")}}
	chat:=types.NewJID("5511999999999",types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info:types.MessageInfo{MessageSource:types.MessageSource{Chat:chat,Sender:chat},ID:"denied",Timestamp:time.Now()}})
	if !b.isUndecryptable(chat.String(),"denied") || len(b.undecryptableRequests.jobs)!=0 {t.Fatal("denied chat must archive without taking a queue slot")}
}
