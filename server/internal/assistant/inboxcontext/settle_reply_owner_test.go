package inboxcontext

import "testing"

// The Lark plugin writes the owner's own messages with no id (they are context only), so a "回复 <id>" note can never
// point at one; instead it writes "（回复了我）" after the sender of a message that quotes one of the owner's. Such a
// message is aimed at the owner, in a chat's context with no notes (an ungrouped chat) and in a batch's or an event's
// with them, alone or with "（@了我）", and a reply to it is in the same exchange. The same lines without the note, a
// note that is no new line's, and the words in a message's text are not.
func TestAddressesOwnerReadsTheReplyToOwnerNote(t *testing.T) {
	cases := []struct {
		name    string
		context string
		fresh   string
		want    bool
	}{
		{
			name:    "ungrouped_chat_no_notes",
			context: "飞书群「示例群」的新消息：\n[12-17 09:50] 李四：大家好\n",
			fresh:   "[12-17 10:02] 张三（回复了我）：好的，我下午看",
			want:    true,
		},
		{
			name: "event_with_id_notes_owner_line_has_no_id",
			context: "飞书群「示例群」里的一件事：\n[12-17 09:50] 李四：大家好 (id=om_1)\n" +
				"[12-17 09:58] 我（自己说的，不归类）：发布推迟到周四\n",
			fresh: "[12-17 10:02] 张三（回复了我）：收到 (id=om_3, 回复 om_2)",
			want:  true,
		},
		{
			name:    "with_at_owner_note_after_it",
			context: "飞书群「示例群」的新消息：\n[12-17 09:50] 李四：大家好 (id=om_1)\n",
			fresh:   "[12-17 10:02] 张三（回复了我）（@了我）：收到 (id=om_3, 回复 om_2)",
			want:    true,
		},
		{
			name: "reply_to_a_message_that_quoted_the_owner",
			context: "飞书群「示例群」的新消息：\n[12-17 09:50] 李四：大家好 (id=om_1)\n" +
				"[12-17 10:02] 张三（回复了我）：收到 (id=om_3, 回复 om_2)\n",
			fresh: "[12-17 10:05] 王五：我也同意 (id=om_4, 回复 om_3)",
			want:  true,
		},
		{
			name: "same_lines_without_the_note_as_on_main",
			context: "飞书群「示例群」的新消息：\n[12-17 09:50] 李四：大家好 (id=om_1)\n" +
				"[12-17 09:58] 我（自己说的，不归类）：发布推迟到周四\n",
			fresh: "[12-17 10:02] 张三：收到 (id=om_3, 回复 om_2)",
			want:  false,
		},
		{
			name:    "ungrouped_without_the_note_as_on_main",
			context: "飞书群「示例群」的新消息：\n[12-17 09:50] 李四：大家好\n",
			fresh:   "[12-17 10:02] 张三：好的，我下午看",
			want:    false,
		},
		{
			name: "noted_line_is_not_new",
			context: "飞书群「示例群」的新消息：\n[12-17 10:02] 张三（回复了我）：收到 (id=om_3, 回复 om_2)\n" +
				"[12-17 10:05] 王五：午饭吃什么 (id=om_4)\n",
			fresh: "[12-17 10:05] 王五：午饭吃什么 (id=om_4)",
			want:  false,
		},
		{
			name:    "words_in_the_text_are_no_note",
			context: "飞书群「示例群」的新消息：\n[12-17 09:50] 李四：大家好\n",
			fresh:   "[12-17 10:02] 张三：谁（回复了我）的消息？",
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AddressesOwner(tc.context+tc.fresh+"\n", tc.fresh); got != tc.want {
				t.Errorf("AddressesOwner(%q) = %v, want %v", tc.fresh, got, tc.want)
			}
		})
	}
}
