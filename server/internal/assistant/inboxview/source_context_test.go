package inboxview

import (
	"reflect"
	"testing"
)

// A context line's sender is shown without the Lark plugin's notes after it: "（回复了我）" (its message quotes one of
// the owner's) as "（@了我）" is, alone or before it; the text keeps its words and loses only the "(id=…)" note. A line
// with neither note reads as before.
func TestParseContextMessagesDropsTheSendersNotes(t *testing.T) {
	context := "飞书群「示例群」的新消息：\n" +
		"[12-17 09:50] 李四：大家好\n" +
		"[12-17 10:02] 张三（回复了我）：好的，我下午看\n" +
		"[12-17 10:03] 王五（回复了我）（@了我）：收到 (id=om_3, 回复 om_2)\n" +
		"[12-17 10:04] 赵六（@了我）：谁（回复了我）的消息？ (id=om_4)"
	want := [][2]string{
		{"李四", "大家好"},
		{"张三", "好的，我下午看"},
		{"王五", "收到"},
		{"赵六", "谁（回复了我）的消息？"},
	}
	if got := ParseContextMessages(context, 10, 200); !reflect.DeepEqual(got, want) {
		t.Errorf("ParseContextMessages = %q, want %q", got, want)
	}
}
