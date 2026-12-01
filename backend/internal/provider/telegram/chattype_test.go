package telegram

import "testing"

// The relay refuses non-private chats; that only works if the adapter reports
// the chat type and the sender's name.
func TestUpdateToInbound_CarriesChatTypeAndSenderName(t *testing.T) {
	up := Update{UpdateID: 1, Message: &Message{
		From: &User{ID: 7, FirstName: "Vic", Username: "vic"},
		Chat: Chat{ID: -100, Type: "supergroup"},
		Text: "hi",
	}}
	in, ok := updateToInbound(up, nil)
	if !ok {
		t.Fatal("expected a message")
	}
	if in.ChatType != "supergroup" {
		t.Errorf("ChatType %q", in.ChatType)
	}
	if in.ProviderUserName != "Vic (@vic)" {
		t.Errorf("ProviderUserName %q", in.ProviderUserName)
	}
}
