package main

import (
	"context"
	"errors"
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

func TestUndecryptableSettledJobsReleaseCapacity(t *testing.T) {
	b:=testBridge(t,newTestClient(&mockLIDStore{}),newTestMessageStore(t),installRecordingLogger(t))
	r:=&b.undecryptableRequests
	r.jobs=map[string]undecryptableRequest{}
	for i:=range undecryptableRequestCapacity { r.jobs[time.Unix(int64(i),0).String()]=undecryptableRequest{chat:"5511999999999@s.whatsapp.net",info:types.MessageInfo{ID:"healed"},expires:time.Now().Add(time.Hour)} }
	r.wake=make(chan struct{},1)
	b.undecryptableWait=func(ctx context.Context,_ time.Duration,_ <-chan struct{})bool {<-ctx.Done();return false}
	b.queueUndecryptableRequest(types.MessageInfo{ID:"still-unreadable"},"5511999999999@s.whatsapp.net")
	r.mu.Lock(); size:=len(r.jobs); remembered:=len(r.seen); r.mu.Unlock()
	if size!=1 || remembered!=0 || b.metrics.undecryptableRequests[3].Load()!=0 {t.Fatal("healed jobs occupied recovery capacity")}
}

func TestUndecryptableDeniedChatDoesNotQueue(t *testing.T) {
	b:=testBridge(t,newTestClient(&mockLIDStore{}),newTestMessageStore(t),installRecordingLogger(t))
	b.Policy=chatPolicyHandle{resolve:func()chatPolicy{return parseChatPolicy("120363000000000001@g.us")}}
	chat:=types.NewJID("5511999999999",types.DefaultUserServer)
	b.handleUndecryptable(&events.UndecryptableMessage{Info:types.MessageInfo{MessageSource:types.MessageSource{Chat:chat,Sender:chat},ID:"denied",Timestamp:time.Now()}})
	if !b.isUndecryptable(chat.String(),"denied") || len(b.undecryptableRequests.jobs)!=0 {t.Fatal("denied chat must archive without taking a queue slot")}
}

func TestUndecryptableAuthenticatedSendRetries(t *testing.T) {
	b:=testBridge(t,newTestClient(&mockLIDStore{}),newTestMessageStore(t),installRecordingLogger(t))
	b.UndecryptableDelay=time.Hour
	chat:=types.NewJID("5511999999999",types.DefaultUserServer)
	info:=types.MessageInfo{MessageSource:types.MessageSource{Chat:chat,Sender:chat},ID:"transient",Timestamp:time.Now()}
	b.handleUndecryptable(&events.UndecryptableMessage{Info:info})
	calls:=0; b.UnavailableRequest=func(context.Context,types.MessageInfo)error {calls++;if calls==1{return errors.New("transient")};return nil}
	b.Connected=func()bool{return true}; b.sessionReady=func()bool{return false}
	if done,_:=b.requestUndecryptable(info,chat.String());done || calls!=0 {t.Fatal("socket alone admitted send")}
	b.sessionReady=func()bool{return true}
	if done,_:=b.requestUndecryptable(info,chat.String());done {t.Fatal("failed attempt settled")}
	if done,sent:=b.requestUndecryptable(info,chat.String());!done || !sent || calls!=2 {t.Fatal("transient failure not retried")}
	if b.metrics.undecryptableRequests[1].Load()!=1 || b.undecryptableRequests.tokens>3.01 {t.Fatal("failed attempts must count and spend their token")}
}
