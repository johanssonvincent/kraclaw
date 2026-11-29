package main

import (
	"context"
	"io"
	"testing"

	"google.golang.org/grpc"

	kraclawv1 "github.com/johanssonvincent/kraclaw/pkg/pb/kraclawv1"
)

// neverRecvStream is a StreamInbound client that never yields a message, so a
// test can inspect what the model did with an opened stream without reading it.
type neverRecvStream struct {
	grpc.ServerStreamingClient[kraclawv1.InboundMessage]
}

func (neverRecvStream) Recv() (*kraclawv1.InboundMessage, error) {
	return nil, io.EOF
}

// A StreamInbound RPC opened for one group can resolve after the user pressed
// esc and picked another group. Installing it then puts the first group's
// output into the second group's transcript (and re-arms reads on the wrong
// stream), so the result must be dropped.
func TestStaleStreamOpenDoesNotHijackAnotherChat(t *testing.T) {
	m := initialModel("test", &apiClient{channels: &mockChannelClient{}})

	// User opened group A: generation 1 was in flight.
	m.chatGroup = &GroupInfo{JID: "chat:a", Name: "a"}
	m.chatState = chatStateConnecting
	m.streamSeq = 1

	// User pressed esc while connecting, then opened group B.
	m = m.cancelInboundStream()
	m.chatGroup = &GroupInfo{JID: "chat:b", Name: "b"}
	m.chatState = chatStateConnecting
	m.streamSeq++

	// Group A's stream finally opens.
	updated, cmd := m.Update(streamOpenedMsg{chatJID: "chat:a", seq: 1, stream: neverRecvStream{}})
	got := updated.(model)

	if got.inboundStream != nil {
		t.Fatal("stream opened for the previous chat was installed on the current chat")
	}

	if got.chatState != chatStateConnecting {
		t.Fatalf("stale stream open changed chat state to %v, want connecting", got.chatState)
	}

	if cmd != nil {
		t.Fatal("stale stream open started reading from the superseded stream")
	}
}

// A read that was already in flight when the user left the chat returns an
// error; treating it as the live stream's disconnect clears the stream the user
// is now using.
func TestStaleChannelOutputDoesNotClearCurrentStream(t *testing.T) {
	m := initialModel("test", &apiClient{channels: &mockChannelClient{}})

	// Group A chatting, generation 1 live.
	m.chatGroup = &GroupInfo{JID: "chat:a", Name: "a"}
	m.chatState = chatStateChatting
	m.streamSeq = 1
	m.inboundStream = neverRecvStream{}
	m.chatMessages = nil

	// esc from chatting, then group B opened: generation 2 live.
	m = m.cancelInboundStream()
	m.chatGroup = &GroupInfo{JID: "chat:b", Name: "b"}
	m.chatState = chatStateConnecting
	m.streamSeq++
	liveStream := neverRecvStream{}
	m.inboundStream = liveStream

	// Group A's pending read reports its cancellation.
	updated, _ := m.Update(channelOutputMsg{seq: 1, err: context.Canceled})
	got := updated.(model)

	if got.inboundStream == nil {
		t.Fatal("stale disconnect cleared the live inbound stream")
	}

	if len(got.chatMessages) != 0 {
		t.Fatalf("stale disconnect appended %d messages to the current transcript", len(got.chatMessages))
	}
}

// Guard the happy path: output carrying the live generation is still applied.
func TestCurrentChannelOutputIsApplied(t *testing.T) {
	m := initialModel("test", &apiClient{channels: &mockChannelClient{}})
	m.chatGroup = &GroupInfo{JID: "chat:a", Name: "a"}
	m.chatState = chatStateChatting
	m.streamSeq = 3
	m.inboundStream = neverRecvStream{}

	updated, _ := m.Update(channelOutputMsg{
		seq: 3,
		msg: &kraclawv1.InboundMessage{Content: "hello"},
	})

	got := updated.(model)
	if len(got.chatMessages) != 1 || got.chatMessages[0].content != "hello" {
		t.Fatalf("expected current stream output to be appended, got %#v", got.chatMessages)
	}
}
