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

// TestBorrowNumbersExplicitCredential 后端指定了凭据，号还是 robot 盖
//
// msg_id 听后端的（事件在它手上），msg_seq 不能也让它自己数：那串号跟着 msg_id
// 走，推送借同一条凭据时取的是同一个池。
func TestBorrowNumbersExplicitCredential(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := r.borrow(
		call("/v2/groups/G/messages", `{"content":"hi","msg_id":"M1"}`, "auto"))

	if got := field(t, body, "msg_id"); got != `"M1"` {
		t.Errorf("覆盖了调用方指定的凭据: %s", got)
	}
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Errorf("msg_seq = %s，想要 1", got)
	}
	if used == nil || !used.Used || used.Seq != 1 {
		t.Errorf("回执不对: %+v", used)
	}
	if left, _ := r.credits.Left("G"); left != 4 {
		t.Errorf("回了一次该剩 4，报了 %d", left)
	}
}

// TestSeqSurvivesAPushInTheMiddle 推送插在两条回复中间，号不能撞
//
// 现场是这样丢的一张图：群里发「特写」，机器人先回「正在生成中」，四十几秒后
// 后台出完图再发一条。中间任何一条推送借走这个群的凭据，两边各数各的就会撞出
// 一样的 (msg_id, msg_seq)，QQ 回 40054005 把后一条去重掉。
func TestSeqSurvivesAPushInTheMiddle(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	reply := func(text string) string {
		body, _ := r.borrow(call("/v2/groups/G/messages",
			`{"content":"`+text+`","msg_id":"M1"}`, "auto"))
		return field(t, body, "msg_seq")
	}
	push := func() string {
		body, _ := r.borrow(call("/v2/groups/G/messages", `{"content":"奇遇"}`, "auto"))
		return field(t, body, "msg_seq")
	}

	seen := map[string]string{}
	for _, one := range []struct{ who, seq string }{
		{"回复：正在生成中", reply("正在生成中")},
		{"推送：奇遇", push()},
		{"回复：图", reply("图")},
		{"推送：开服", push()},
	} {
		if before, dup := seen[one.seq]; dup {
			t.Fatalf("msg_seq %s 撞了：%s 和 %s", one.seq, before, one.who)
		}
		seen[one.seq] = one.who
		t.Logf("msg_seq=%s  %s", one.seq, one.who)
	}
}

// TestStampKeepsOtherCredentialSeparate 回一条已经不是最新的消息，用它自己那串号
//
// 后端处理得慢，群里又来了新消息。这时候 latest 已经换人了，但后端回的还是旧
// 那条 —— 两条凭据各有各的号，不能混。
func TestStampKeepsOtherCredentialSeparate(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, _ := r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Fatalf("M1 第一次该是 1，给了 %s", got)
	}

	// 群里来了新消息
	r.credits.Message("groups", "G", "M2")

	// 后端还在回 M1，该接着 M1 的号数
	body, _ = r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if got := field(t, body, "msg_seq"); got != "2" {
		t.Errorf("M1 第二次该是 2，给了 %s", got)
	}

	// 推送借的是 M2，它自己从 1 开始
	body, _ = r.borrow(call("/v2/groups/G/messages", `{"content":"x"}`, "auto"))
	if got := field(t, body, "msg_id"); got != `"M2"` {
		t.Errorf("该借最新的 M2，借到 %s", got)
	}
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Errorf("M2 第一次该是 1，给了 %s", got)
	}
}

// TestStampAdoptsUnknownCredential 没见过的 msg_id 也得给个号
//
// robot 重启过，后端手上还攥着重启前的事件。认不出来就不盖号，QQ 默认当 1，

// TestBorrowSkipsWhenNotAuto 不写 passive 就一个字节不改，透传承诺不破
func TestBorrowSkipsWhenNotAuto(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, ""))
	if field(t, body, "msg_seq") != "" {
		t.Errorf("没写 passive 却动了 body")
	}
	if used != nil {
		t.Errorf("没写 passive 却报了 %+v", used)
	}
	if left, _ := r.credits.Left("G"); left != 5 {
		t.Errorf("没写 passive 却扣了额度，剩 %d", left)
	}
}

// TestStampCountsAgainstBudget 后端自己回的那几条也占 5 次的额度
func TestStampCountsAgainstBudget(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	for i := 1; i <= 5; i++ {
		body, _ := r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
		if got := field(t, body, "msg_seq"); got == "" {
			t.Fatalf("第 %d 次没盖上号", i)
		}
	}
	if left, _ := r.credits.Left("G"); left != 0 {
		t.Errorf("该剩 0 次，报了 %d", left)
	}

	// 第 6 次超了上限：摘掉凭据走主动消息，别攥着一张必被拒的发过去
	body, used := r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if got := field(t, body, "msg_id"); got != "" {
		t.Errorf("用满了还带着凭据: %s", got)
	}
	if got := field(t, body, "msg_seq"); got != "" {
		t.Errorf("用满了还盖号: %s", got)
	}
	if used == nil || used.Used {
		t.Errorf("该如实报这条烧了主动配额: %+v", used)
	}
}

// TestBorrowSwapsToAFresherCredential 后端指定的那条用满了，换群里更新的一条
//
// 后端在出图，这期间群里又有人说话 —— 那条是新凭据，五次没用过。与其退成主动
// 消息（要额度、要过审），不如换一条接着免费发。
func TestBorrowSwapsToAFresherCredential(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")
	for i := 0; i < 5; i++ {
		r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	}

	// 群里来了新消息
	r.credits.Message("groups", "G", "M2")

	body, used := r.borrow(call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if got := field(t, body, "msg_id"); got != `"M2"` {
		t.Errorf("该换成没用过的 M2，给了 %s", got)
	}
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Errorf("M2 第一次该是 1，给了 %s", got)
	}
	if used == nil || !used.Used {
		t.Errorf("换成功了该报 used: %+v", used)
	}
}

// TestBorrowFallsBackToActive 一条能用的都没有，摘掉凭据走主动消息
//
// 哪怕后端用的是 event.send：它手上那条过期了，robot 也不该让这条消息死在
// 40054xxx 上 —— 烧配额至少发得出去。
func TestBorrowFallsBackToActive(t *testing.T) {
	r := relay()

	body, used := r.borrow(
		call("/v2/groups/G/messages", `{"content":"图","msg_id":"早没了的"}`, "auto"))

	if got := field(t, body, "msg_id"); got != "" {
		t.Errorf("该摘掉过期凭据，还留着 %s", got)
	}
	if got := field(t, body, "content"); got != `"图"` {
		t.Errorf("正文被改坏了: %s", got)
	}
	if used == nil || used.Used {
		t.Errorf("该如实报这条烧了主动配额: %+v", used)
	}
}

// TestBorrowPrefersKnownOverUnknown robot 重启过，后端手上那条它不认识
//
// 不猜。observe 不挑事件类型，后端能有的凭据 robot 都记了；真认不出来只可能是
// robot 自己重启过。这时候有一条已知的就用已知的，一条都没有就走主动消息 ——
// 赌一张可能已经死掉的凭据，输了这条消息就没了。
func TestBorrowPrefersKnownOverUnknown(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "重启后收到的")

	body, used := r.borrow(
		call("/v2/groups/G/messages", `{"msg_id":"重启前的"}`, "auto"))

	if got := field(t, body, "msg_id"); got != `"重启后收到的"` {
		t.Errorf("该换成 robot 认识的那条，给了 %s", got)
	}
	if used == nil || !used.Used {
		t.Errorf("换成功了该报 used: %+v", used)
	}
}

// TestBorrowLeavesBodyAloneWhenNothingToDo 本来就没带凭据、也借不到，一个字节不动
func TestBorrowLeavesBodyAloneWhenNothingToDo(t *testing.T) {
	r := relay()
	raw := `{"content":"广播","msg_type":0}`

	body, used := r.borrow(call("/v2/groups/G/messages", raw, "auto"))
	if string(body) != raw {
		t.Errorf("没事可做却改了 body:\n  原 %s\n  后 %s", raw, body)
	}
	if used == nil || used.Used {
		t.Errorf("该报走了主动消息: %+v", used)
	}
}
