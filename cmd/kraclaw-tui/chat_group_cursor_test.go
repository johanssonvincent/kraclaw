package main

import "testing"

// A group list that shrinks while the messages tab is open (a group deleted by
// another client, followed by a refresh) used to leave chatGroupCursor pointing
// past the end of the slice: pressing enter then indexed m.groups directly and
// panicked, taking the whole TUI down. The other tab cursors are already
// clamped on refresh; the chat cursor was not.
func TestChatGroupCursorClampedWhenGroupsShrink(t *testing.T) {
	m := initialModel("test", &apiClient{channels: &mockChannelClient{}})
	m.activeTab = tabMessages
	m.chatState = chatStateSelectGroup
	m.groups = []GroupInfo{{JID: "tui:a"}, {JID: "tui:b"}, {JID: "tui:c"}}
	m.chatGroupCursor = 2

	// Refresh after a server-side deletion: three groups become one.
	updated, _ := m.Update(groupsMsg{groups: []GroupInfo{{JID: "tui:a"}}})
	m1 := updated.(model)

	if len(m1.groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(m1.groups))
	}

	if m1.chatGroupCursor >= len(m1.groups) {
		t.Fatalf("chat cursor = %d with %d groups left; pressing enter would panic",
			m1.chatGroupCursor, len(m1.groups))
	}

	// Enter must open the group that is actually still listed.
	updated, _ = m1.updateChat(keyPress("enter"))
	m2 := updated.(model)

	if m2.chatGroup == nil || m2.chatGroup.JID != "tui:a" {
		t.Fatalf("enter opened %#v, want the remaining group tui:a", m2.chatGroup)
	}
}
