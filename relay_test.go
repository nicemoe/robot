package main

import (
	"encoding/json"
	"testing"

	"robot/book"
	"robot/wire"
)

func TestTargetRecognisesMessagePaths(t *testing.T) {
	cases := []struct {
		path  string
		kind  string
		scene string
	}{
		{"/v2/groups/ABC/messages", "groups", "ABC"},
		{"/v2/users/XYZ/messages", "users", "XYZ"},

		// 不是发消息的接口，没有「会话」这回事，也就无从借凭据
		{"/v2/groups/ABC/info", "", ""},
		{"/v2/groups/ABC/files", "", ""},
		{"/v2/groups/ABC/messages/MSG1", "", ""},
		{"/v2/groups/join_approval_strategy", "", ""},
		{"/gateway", "", ""},
		{"/robot/groups", "", ""},
		{"", "", ""},
	}

	for _, one := range cases {
		kind, scene := target(one.path)
		if kind != one.kind || scene != one.scene {
			t.Errorf("target(%q) = %q/%q，想要 %q/%q",
				one.path, kind, scene, one.kind, one.scene)
		}
	}
}

// relay 造一个够 borrow 用的 Relay
func relay() *Relay {
	return &Relay{credits: book.NewCredits()}
}

// call 造一次调用
func call(path, body, passive string) *wire.Call {
	return &wire.Call{
		Method: "POST", Path: path,
		Body: json.RawMessage(body), Passive: passive,
	}
}

// field 从 body 里取一个字段的字符串值
func field(t *testing.T, body json.RawMessage, key string) string {
	t.Helper()

	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("body 不是 JSON: %s", body)
	}
	if value, ok := out[key]; ok {
		return string(mustJSON(t, value))
	}
	return ""
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()

	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBorrowIsOptIn(t *testing.T) {
	// 默认一个字节不改 —— 透传承诺不破
	r := relay()
	r.credits.Message("groups", "G", "M1")

	one := call("/v2/groups/G/messages", `{"content":"hi"}`, "")
	body, used := r.borrow(one)

	if string(body) != `{"content":"hi"}` {
		t.Errorf("没开 passive 却动了 body: %s", body)
	}
	if used != nil {
		t.Errorf("没开 passive 却报了 %+v", used)
	}
}

func TestBorrowInjectsCredential(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := r.borrow(call("/v2/groups/G/messages", `{"content":"hi"}`, "auto"))

	if got := field(t, body, "msg_id"); got != `"M1"` {
		t.Errorf("msg_id = %s", got)
	}
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Errorf("msg_seq = %s", got)
	}
	if got := field(t, body, "content"); got != `"hi"` {
		t.Errorf("原有字段被弄丢了: %s", got)
	}
	if used == nil || !used.Used || used.Seq != 1 {
		t.Errorf("回执没如实说: %+v", used)
	}
}

func TestBorrowReportsWhenNothingToBorrow(t *testing.T) {
	// 没凭据可借时 body 不动，但要告诉后端这条烧的是主动消息额度
	r := relay()

	body, used := r.borrow(call("/v2/groups/没见过/messages", `{"content":"hi"}`, "auto"))

	if string(body) != `{"content":"hi"}` {
		t.Errorf("借不到却动了 body: %s", body)
	}
	if used == nil || used.Used {
		t.Errorf("该如实报 used=false，拿到 %+v", used)
	}
}

func TestBorrowRespectsExplicitMsgID(t *testing.T) {
	// body 里自己写了 msg_id，那是调用方明确要用哪条凭据，不能覆盖
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := r.borrow(
		call("/v2/groups/G/messages", `{"content":"hi","msg_id":"自己的"}`, "auto"))

	if got := field(t, body, "msg_id"); got != `"自己的"` {
		t.Errorf("覆盖了调用方指定的凭据: %s", got)
	}
	if used != nil {
		t.Errorf("没借却报了 %+v", used)
	}
	// 而且不该白白消耗掉一次额度
	if left, _ := r.credits.Left("G"); left != 5 {
		t.Errorf("没借却扣了额度，还剩 %d", left)
	}
}

func TestBorrowSkipsNonMessagePaths(t *testing.T) {
	// 查群信息之类的接口没有凭据这回事，开了 auto 也不该动
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := r.borrow(call("/v2/groups/G/info", `{}`, "auto"))

	if string(body) != `{}` || used != nil {
		t.Errorf("非发消息接口被动了: body=%s used=%+v", body, used)
	}
}

func TestBorrowHandlesEmptyBody(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := r.borrow(call("/v2/groups/G/messages", "", "auto"))

	if got := field(t, body, "msg_id"); got != `"M1"` {
		t.Errorf("空 body 时没补上凭据: %s", body)
	}
	if used == nil || !used.Used {
		t.Errorf("回执不对: %+v", used)
	}
}

func TestBorrowUsesEventID(t *testing.T) {
	// 通知类事件的凭据是 event_id，字段名不一样
	r := relay()
	r.credits.Event("groups", "G", "E1")

	body, used := r.borrow(call("/v2/groups/G/messages", `{"content":"hi"}`, "auto"))

	if got := field(t, body, "event_id"); got != `"E1"` {
		t.Errorf("event_id = %s", got)
	}
	if field(t, body, "msg_id") != "" {
		t.Error("不该同时塞 msg_id")
	}
	if used == nil || used.EventID != "E1" {
		t.Errorf("回执不对: %+v", used)
	}
}

func TestBorrowSeqKeepsIncreasing(t *testing.T) {
	// 相同的 msg_id + msg_seq 重复发会被 QQ 拒
	r := relay()
	r.credits.Message("groups", "G", "M1")

	seen := map[string]bool{}
	for i := 0; i < 5; i++ {
		body, _ := r.borrow(call("/v2/groups/G/messages", `{"content":"x"}`, "auto"))
		seq := field(t, body, "msg_seq")
		if seen[seq] {
			t.Fatalf("msg_seq 重了: %s", seq)
		}
		seen[seq] = true
	}
}

// TestNoteKeepsBorrowOffUsedSeq 后端自己回过一条，借的时候不能再发同一个号
//
// 现场是这样丢的一张图：群里有人发「特写」，机器人先回一句「正在生成中」（带
// msg_id，msg_seq=1），四十几秒后后台出完图，走 borrow 发第二条。这四十几秒里
// 群里没人再说话，borrow 借到的还是那条「特写」—— 同一个 msg_id，seq 又从 1
// 发，QQ 回 40054005 消息被去重，图就没了。
func TestNoteKeepsBorrowOffUsedSeq(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	// 后端手上有事件，直接回，不走 borrow
	r.note(call("/v2/groups/G/messages", `{"content":"正在生成中","msg_id":"M1","msg_seq":1}`, ""))

	body, used := r.borrow(call("/v2/groups/G/messages", `{"content":"图"}`, "auto"))
	if seq := field(t, body, "msg_seq"); seq == "1" {
		t.Fatalf("借到了后端已经用掉的 msg_seq=1，QQ 会当重复消息丢掉")
	} else if seq != "2" {
		t.Errorf("msg_seq = %s，想要 2", seq)
	}
	if !used.Used || used.MsgID != "M1" {
		t.Errorf("回执不对: %+v", used)
	}
}

// TestNoteCountsAgainstBudget 后端自己回的那几条也要占额度
//
// 群聊一张凭据只能回 5 次。不记的话 Left 只数 borrow，会报得比实际多。
func TestNoteCountsAgainstBudget(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	if left, _ := r.credits.Left("G"); left != 5 {
		t.Fatalf("刚来的消息该剩 5 次，报了 %d", left)
	}

	r.note(call("/v2/groups/G/messages", `{"msg_id":"M1","msg_seq":3}`, ""))
	if left, _ := r.credits.Left("G"); left != 2 {
		t.Errorf("用到第 3 号了该剩 2 次，报了 %d", left)
	}
}

// TestNoteDefaultsSeqToOne msg_seq 不写的时候 QQ 默认当 1，记账也得当 1
func TestNoteDefaultsSeqToOne(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")
	r.note(call("/v2/groups/G/messages", `{"content":"hi","msg_id":"M1"}`, ""))

	body, _ := r.borrow(call("/v2/groups/G/messages", `{"content":"x"}`, "auto"))
	if seq := field(t, body, "msg_seq"); seq != "2" {
		t.Errorf("msg_seq = %s，想要 2", seq)
	}
}

// TestNoteIgnoresOtherCredential 回的是别的 msg_id，跟这张凭据无关
//
// 后端可能在回一条更早的消息（那条的号它自己数）。那串号跟当前凭据不是一回事，
// 记到当前凭据上会白白吃掉额度。
func TestNoteIgnoresOtherCredential(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M2")
	r.note(call("/v2/groups/G/messages", `{"msg_id":"M1","msg_seq":4}`, ""))

	body, _ := r.borrow(call("/v2/groups/G/messages", `{"content":"x"}`, "auto"))
	if seq := field(t, body, "msg_seq"); seq != "1" {
		t.Errorf("msg_seq = %s，想要 1（M1 的号不该记到 M2 头上）", seq)
	}
}

// TestNoteSkipsNonMessagePaths 别的接口没有会话，更没有 msg_seq
func TestNoteSkipsNonMessagePaths(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")
	r.note(call("/v2/groups/G/info", `{"msg_id":"M1","msg_seq":4}`, ""))

	if left, _ := r.credits.Left("G"); left != 5 {
		t.Errorf("查群信息不该吃额度，剩 %d", left)
	}
}

// TestNoteSurvivesJunkBody body 不是 JSON、或者根本没 body，不能炸
func TestNoteSurvivesJunkBody(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	r.note(call("/v2/groups/G/messages", "", ""))
	r.note(call("/v2/groups/G/messages", `不是 JSON`, ""))
	r.note(call("/v2/groups/G/messages", `{"content":"没带凭据"}`, ""))

	if left, _ := r.credits.Left("G"); left != 5 {
		t.Errorf("这些都不该动账，剩 %d", left)
	}
}
