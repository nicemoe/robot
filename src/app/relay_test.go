package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"robot/src/book"
	"robot/src/config"
	"robot/src/logs"
	"robot/src/qq"
	"robot/src/wire"
)

func TestHeardUsesSenderNickname(t *testing.T) {
	dir := t.TempDir()
	roster, err := book.Open(filepath.Join(dir, "data.json"), "app")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{book: roster}
	logs.Setup("info", dir, 0)
	t.Cleanup(func() { logs.Setup("info", "", 0) })

	cases := []struct {
		body string
		want string
	}{
		{`{"group_openid":"G","author":{"id":"U","username":"小明","member_nickname":"群名片"},"content":"早上好"}`,
			"[接收] 群聊 <- G | 群名片(U): 早上好"},
		{`{"group_openid":"80C14DA793B281B88BE8202F2F683115","author":{"id":"0FE17F6E5AB1B452936FAC6DCDCF67C2","username":"小明"},"content":"晚上好"}`,
			"[接收] 群聊 <- 80C14DA793B281B88BE8202F2F683115 | 小明(0FE17F6E5AB1B452936FAC6DCDCF67C2): 晚上好"},
		{`{"author":{"id":"U","username":"小明"},"content":"你好"}`,
			"[接收] 私聊 <- 小明(U): 你好"},
		{`{"author":{"id":"U"},"content":"在吗"}`, "[接收] 私聊 <- U: 在吗"},
	}
	for _, one := range cases {
		r.heard(&qq.Payload{Data: json.RawMessage(one.body)})
	}
	logs.Close()

	raw, err := os.ReadFile(filepath.Join(dir, time.Now().Format("2006-01-02")+".log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range cases {
		if !strings.Contains(string(raw), one.want) {
			t.Errorf("missing %q in receive log:\n%s", one.want, raw)
		}
	}
}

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
	body, used := borrowed(t, r, one)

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

	body, used := borrowed(t, r, call("/v2/groups/G/messages", `{"content":"hi"}`, "auto"))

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

	body, used := borrowed(t, r, call("/v2/groups/没见过/messages", `{"content":"hi"}`, "auto"))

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

	body, used := borrowed(t, r, call("/v2/groups/G/info", `{}`, "auto"))

	if string(body) != `{}` || used != nil {
		t.Errorf("非发消息接口被动了: body=%s used=%+v", body, used)
	}
}

func TestBorrowHandlesEmptyBody(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := borrowed(t, r, call("/v2/groups/G/messages", "", "auto"))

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

	body, used := borrowed(t, r, call("/v2/groups/G/messages", `{"content":"hi"}`, "auto"))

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
		body, _ := borrowed(t, r, call("/v2/groups/G/messages", `{"content":"x"}`, "auto"))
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

	body, used := borrowed(t, r,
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
	if left, _ := r.credits.Left("groups", "G"); left != 4 {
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
		body, _ := borrowed(t, r, call("/v2/groups/G/messages",
			`{"content":"`+text+`","msg_id":"M1"}`, "auto"))
		return field(t, body, "msg_seq")
	}
	push := func() string {
		body, _ := borrowed(t, r, call("/v2/groups/G/messages", `{"content":"奇遇"}`, "auto"))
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

	body, _ := borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Fatalf("M1 第一次该是 1，给了 %s", got)
	}

	// 群里来了新消息
	r.credits.Message("groups", "G", "M2")

	// 后端还在回 M1，该接着 M1 的号数
	body, _ = borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if got := field(t, body, "msg_seq"); got != "2" {
		t.Errorf("M1 第二次该是 2，给了 %s", got)
	}

	// 推送借的是 M2，它自己从 1 开始
	body, _ = borrowed(t, r, call("/v2/groups/G/messages", `{"content":"x"}`, "auto"))
	if got := field(t, body, "msg_id"); got != `"M2"` {
		t.Errorf("该借最新的 M2，借到 %s", got)
	}
	if got := field(t, body, "msg_seq"); got != "1" {
		t.Errorf("M2 第一次该是 1，给了 %s", got)
	}
}

// TestBorrowSkipsWhenNotAuto 不写 passive 就一个字节不改，透传承诺不破
func TestBorrowSkipsWhenNotAuto(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	body, used := borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, ""))
	if field(t, body, "msg_seq") != "" {
		t.Errorf("没写 passive 却动了 body")
	}
	if used != nil {
		t.Errorf("没写 passive 却报了 %+v", used)
	}
	if left, _ := r.credits.Left("groups", "G"); left != 5 {
		t.Errorf("没写 passive 却扣了额度，剩 %d", left)
	}
}

// TestStampCountsAgainstBudget 后端自己回的那几条也占 5 次的额度
func TestStampCountsAgainstBudget(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")

	for i := 1; i <= 5; i++ {
		body, _ := borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
		if got := field(t, body, "msg_seq"); got == "" {
			t.Fatalf("第 %d 次没盖上号", i)
		}
	}
	if left, _ := r.credits.Left("groups", "G"); left != 0 {
		t.Errorf("该剩 0 次，报了 %d", left)
	}

	// 第 6 次超了上限：摘掉凭据走主动消息，别攥着一张必被拒的发过去
	body, used := borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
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
		borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	}

	// 群里来了新消息
	r.credits.Message("groups", "G", "M2")

	body, used := borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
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

	body, used := borrowed(t, r,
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

	body, used := borrowed(t, r,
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

	body, used := borrowed(t, r, call("/v2/groups/G/messages", raw, "auto"))
	if string(body) != raw {
		t.Errorf("没事可做却改了 body:\n  原 %s\n  后 %s", raw, body)
	}
	if used == nil || used.Used {
		t.Errorf("该报走了主动消息: %+v", used)
	}
}

func TestRelayReportsAppIDInBufferedMessage(t *testing.T) {
	frames := make(chan wire.Event, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("X-Bot-Id") != "4013755093" {
			t.Error("connection must use bot_id")
		}
		conn, err := upgrader.Upgrade(w, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()

		var frame wire.Event
		if err := conn.ReadJSON(&frame); err != nil {
			t.Error(err)
			return
		}
		frames <- frame
		conn.ReadMessage()
	}))
	defer server.Close()

	sub, err := qq.Subscribe([]string{"C2C_MESSAGE_CREATE"})
	if err != nil {
		t.Fatal(err)
	}
	down := wire.New(wire.Options{
		URL:   "ws" + strings.TrimPrefix(server.URL, "http"),
		BotID: "4013755093",
	}, nil)
	relay := &Relay{
		appID:   "102134274",
		sub:     sub,
		credits: book.NewCredits(),
		down:    down,
	}
	body := json.RawMessage(`{"id":"M1","author":{"id":"U1","username":"小明"},"content":"hello"}`)
	relay.Handle(&qq.Payload{Type: "C2C_MESSAGE_CREATE", Data: body})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go down.Run(ctx, time.Millisecond)

	select {
	case frame := <-frames:
		if frame.AppID != "102134274" {
			t.Errorf("app_id = %q", frame.AppID)
		}
		if frame.Type != wire.KindEvent || frame.Payload.Type != "C2C_MESSAGE_CREATE" {
			t.Errorf("unexpected event: %+v", frame)
		}
		want := `{"author":{"id":"U1","nickname":"小明"},"content":"hello","id":"M1"}`
		if string(frame.Payload.Data) != want {
			t.Errorf("unexpected payload: %s", frame.Payload.Data)
		}
	case <-ctx.Done():
		t.Fatal("buffered event was not forwarded")
	}
}

func borrowed(t *testing.T, r *Relay, call *wire.Call) (json.RawMessage, *wire.Passive) {
	t.Helper()
	body, used, err := r.borrow(call)
	if err != nil {
		t.Fatal(err)
	}
	return body, used
}

func TestBorrowRejectsInvalidBody(t *testing.T) {
	for _, body := range []string{`{`, `[]`, `null`, `{"msg_id":123}`, `{"event_id":true}`} {
		r := relay()
		r.credits.Message("groups", "G", "M1")
		out := r.Dispatch(context.Background(), call("/v2/groups/G/messages", body, "auto"))
		if out.Status != 0 || !strings.Contains(string(out.Body), "decode message") {
			t.Errorf("body=%s: %+v", body, out)
		}
		if left, _ := r.credits.Left("groups", "G"); left != 5 {
			t.Errorf("invalid body consumed credit: %d", left)
		}
	}
}

func TestBorrowSkipsOtherMethods(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "G", "M1")
	one := call("/v2/groups/G/messages", `{}`, "auto")
	one.Method = http.MethodGet
	body, used := borrowed(t, r, one)
	if string(body) != `{}` || used != nil {
		t.Fatalf("GET was changed: %s %+v", body, used)
	}
}

func TestBorrowClearsOrphanSequence(t *testing.T) {
	body, used := borrowed(t, relay(), call("/v2/groups/G/messages", `{"msg_seq":9}`, "auto"))
	if field(t, body, "msg_seq") != "" || used.Used {
		t.Fatalf("active message kept sequence: %s %+v", body, used)
	}
}

func TestBorrowClearsEmptyOrNullCredentials(t *testing.T) {
	for _, raw := range []string{
		`{"content":"hi","msg_id":""}`,
		`{"content":"hi","msg_id":null,"event_id":null}`,
	} {
		body, used := borrowed(t, relay(), call("/v2/groups/G/messages", raw, "auto"))
		if field(t, body, "msg_id") != "" || field(t, body, "event_id") != "" || used.Used {
			t.Fatalf("raw=%s kept empty credentials: %s %+v", raw, body, used)
		}
	}
}

func TestBorrowCannotUseAnotherGroupCredential(t *testing.T) {
	r := relay()
	r.credits.Message("groups", "other", "M1")
	r.credits.Message("groups", "G", "M2")
	body, used := borrowed(t, r, call("/v2/groups/G/messages", `{"msg_id":"M1"}`, "auto"))
	if field(t, body, "msg_id") != `"M2"` || used.MsgID != "M2" {
		t.Fatalf("used another group's credential: %s %+v", body, used)
	}
	if left, _ := r.credits.Left("groups", "other"); left != 5 {
		t.Fatalf("other group's credit was consumed: %d", left)
	}
}

func TestObserveEventTypesAndCredentials(t *testing.T) {
	dir := t.TempDir()
	roster, err := book.Open(filepath.Join(dir, "data.json"), "app")
	if err != nil {
		t.Fatal(err)
	}
	roster.Touch("G1")
	roster.Describe("G1", "群1", 10)
	r := &Relay{
		ctx:     context.Background(),
		book:    roster,
		credits: book.NewCredits(),
	}
	t.Cleanup(r.jobs.Wait)

	// 1. INTERACTION_CREATE 的 d.id 不是 msg_id，应记外层 event_id 且不覆盖有效 msg_id
	r.credits.Message("groups", "G1", "M1")
	var inter eventBody
	if err := json.Unmarshal([]byte(`{"id":"INTERACT_1","group_openid":"G1"}`), &inter); err != nil {
		t.Fatal(err)
	}
	r.observeBody(&qq.Payload{Type: "INTERACTION_CREATE", ID: "EV_INT"}, &inter)
	if msgID, _, seq := r.credits.Take("groups", "G1"); msgID != "M1" || seq != 1 {
		t.Fatalf("INTERACTION_CREATE corrupted msg_id: %q/%d", msgID, seq)
	}
	if seq := r.credits.Stamp("groups", "G1", "INTERACT_1"); seq != 0 {
		t.Fatalf("interaction id was wrongly stored as msg_id: seq=%d", seq)
	}
	if seq := r.credits.Stamp("groups", "G1", "EV_INT"); seq != 1 {
		t.Fatalf("interaction event_id was not stored: seq=%d", seq)
	}

	// 2. FRIEND_ADD 使用 d.openid 记下单聊 event_id
	var friend eventBody
	if err := json.Unmarshal([]byte(`{"openid":"U1"}`), &friend); err != nil {
		t.Fatal(err)
	}
	r.observeBody(&qq.Payload{Type: "FRIEND_ADD", ID: "EV_FRIEND"}, &friend)
	if _, eventID, seq := r.credits.Take("users", "U1"); eventID != "EV_FRIEND" || seq != 1 {
		t.Fatalf("FRIEND_ADD credential not recorded: %q/%d", eventID, seq)
	}

	// 3. GROUP_DEL_ROBOT 不记录凭据并移出名册
	var del eventBody
	if err := json.Unmarshal([]byte(`{"group_openid":"G2"}`), &del); err != nil {
		t.Fatal(err)
	}
	r.book.Touch("G2")
	r.observeBody(&qq.Payload{Type: "GROUP_DEL_ROBOT", ID: "EV_DEL"}, &del)
	if _, eventID, seq := r.credits.Take("groups", "G2"); eventID != "" || seq != 0 {
		t.Fatalf("GROUP_DEL_ROBOT should not record credential: %q/%d", eventID, seq)
	}
	if len(r.book.List()) != 1 {
		t.Fatalf("G2 should be removed, remaining=%d", len(r.book.List()))
	}
}

func TestPayloadIgnoresNullMediaAndKeyboard(t *testing.T) {
	summary, passive, seq := payload(json.RawMessage(`{"content":"hello","keyboard":null,"media":null,"msg_id":"M1","msg_seq":2}`))
	if summary != "hello" {
		t.Fatalf("summary = %q, want hello", summary)
	}
	if !passive || seq != 2 {
		t.Fatalf("passive=%v seq=%d, want true/2", passive, seq)
	}
}

func TestStatusReportsZeroWhenTokenNotFetched(t *testing.T) {
	dir := t.TempDir()
	store, err := book.Open(filepath.Join(dir, "data.json"), "app")
	if err != nil {
		t.Fatal(err)
	}
	client := qq.New(&config.Config{Auth: config.Auth{AppID: "app", Secret: "secret"}})
	r := &Relay{
		book:    store,
		client:  client,
		gateway: qq.NewGateway(client, 1, nil, nil),
	}

	out := r.internal(&wire.Call{Echo: json.RawMessage(`1`), Path: "/robot/status"})
	var body struct {
		TokenExpires int64 `json:"token_expires"`
	}
	if err := json.Unmarshal(out.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.TokenExpires != 0 {
		t.Fatalf("token_expires = %d, want 0", body.TokenExpires)
	}
}

func TestOnceCooldownPreventsImmediateRetryOnFailure(t *testing.T) {
	var runs atomic.Int32
	r := &Relay{ctx: context.Background()}

	r.once("info:G1", func() bool {
		runs.Add(1)
		return false
	})
	r.jobs.Wait()

	// 失败后处于冷却期，不应立刻再跑
	r.once("info:G1", func() bool {
		runs.Add(1)
		return true
	})
	r.jobs.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("runs = %d, want 1 due to cooldown", got)
	}
}

func TestSentUsesRememberedPrivateNickname(t *testing.T) {
	dir := t.TempDir()
	r := &Relay{credits: book.NewCredits()}
	logs.Setup("info", dir, 0)
	t.Cleanup(func() { logs.Setup("info", "", 0) })

	frame := &qq.Payload{
		Type: "C2C_MESSAGE_CREATE",
		Data: json.RawMessage(`{"id":"M1","content":"G","author":{"id":"71605A587AE23362FE9681C10FBCBED3","user_openid":"71605A587AE23362FE9681C10FBCBED3","username":"神奇"}}`),
	}
	var body eventBody
	if err := json.Unmarshal(frame.Data, &body); err != nil {
		t.Fatal(err)
	}
	r.observeBody(frame, &body)

	r.sent("users", "71605A587AE23362FE9681C10FBCBED3", json.RawMessage(`{"content":"收到"}`), &wire.Passive{Used: true, Seq: 1})
	r.sent("users", "UNKNOWN_OPENID", json.RawMessage(`{"content":"主动推送"}`), nil)
	logs.Close()

	raw, err := os.ReadFile(filepath.Join(dir, time.Now().Format("2006-01-02")+".log"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"[发送] 私聊 -> 神奇(71605A587AE23362FE9681C10FBCBED3) (被动 #1): 收到",
		"[发送] 私聊 -> UNKNOWN_OPENID (主动): 主动推送",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in send log:\n%s", want, text)
		}
	}
}

func TestApplyIdentityNotifiesReadyOnceOnChange(t *testing.T) {
	connected := make(chan struct{}, 1)
	notices := make(chan wire.Notice, 2)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(w, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()

		for {
			var notice wire.Notice
			if err := conn.ReadJSON(&notice); err != nil {
				return
			}
			notices <- notice
		}
	}))
	defer server.Close()

	store, err := book.Open(filepath.Join(t.TempDir(), "data.json"), "app-test")
	if err != nil {
		t.Fatal(err)
	}
	down := wire.New(wire.Options{
		URL:   "ws" + strings.TrimPrefix(server.URL, "http"),
		BotID: "4010369089",
	}, nil)
	down.Greet(func() []any {
		select {
		case connected <- struct{}{}:
		default:
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		down.Run(ctx, 50*time.Millisecond)
		close(done)
	}()

	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("timed out waiting for backend connection")
	}

	var calls atomic.Int32
	r := &Relay{
		book: store,
		down: down,
		onIdentity: func() {
			calls.Add(1)
			if err := down.SendLive(wire.Ready(map[string]any{
				"bot":    "4010369089",
				"app_id": "app-test",
				"openid": store.OpenID(),
			})); err != nil {
				t.Errorf("SendLive ready: %v", err)
			}
		},
	}

	if r.applyIdentity("") {
		t.Fatal("empty openid should fail")
	}
	if calls.Load() != 0 {
		t.Fatalf("calls after empty openid = %d, want 0", calls.Load())
	}

	const wantOpenID = "F88351C19531DC0E23E3EA465C41F37A"
	if !r.applyIdentity(wantOpenID) {
		t.Fatal("first applyIdentity failed")
	}
	if !r.applyIdentity(wantOpenID) {
		t.Fatal("repeat applyIdentity failed")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	select {
	case notice := <-notices:
		if notice.Type != wire.KindRobot || notice.Event != "ready" {
			t.Fatalf("unexpected notice: %+v", notice)
		}
		data, _ := notice.Data.(map[string]any)
		if got, _ := data["openid"].(string); got != wantOpenID {
			t.Fatalf("ready openid = %q, want %q", got, wantOpenID)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for updated ready frame")
	}

	cancel()
	<-done
}

func TestHandleLearnsIdentityFromMentionBeforeForwardingEvent(t *testing.T) {
	connected := make(chan struct{}, 1)
	received := make(chan string, 4)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(w, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			received <- string(raw)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	store, err := book.Open(filepath.Join(dir, "data.json"), "app-test")
	if err != nil {
		t.Fatal(err)
	}
	store.Touch("G1")
	store.Describe("G1", "测试群", 1)
	sub, err := qq.Subscribe([]string{"GROUP_MESSAGE_CREATE"})
	if err != nil {
		t.Fatal(err)
	}
	down := wire.New(wire.Options{
		URL:   "ws" + strings.TrimPrefix(server.URL, "http"),
		BotID: "4010369089",
	}, nil)
	down.Greet(func() []any {
		select {
		case connected <- struct{}{}:
		default:
		}
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		down.Run(ctx, 50*time.Millisecond)
		close(done)
	}()

	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("timed out waiting for backend connection")
	}

	const wantOpenID = "F88351C19531DC0E23E3EA465C41F37A"
	r := &Relay{
		ctx:     ctx,
		appID:   "app-test",
		sub:     sub,
		book:    store,
		credits: book.NewCredits(),
		down:    down,
		onIdentity: func() {
			if err := down.SendLive(wire.Ready(map[string]any{
				"bot":    "4010369089",
				"app_id": "app-test",
				"openid": store.OpenID(),
			})); err != nil {
				t.Errorf("SendLive ready: %v", err)
			}
		},
	}

	// 只传 mentions.is_you=true（未设 client，证明无需 HTTP 查 bot_state）。
	r.Handle(&qq.Payload{
		Type: "GROUP_MESSAGE_CREATE",
		Data: json.RawMessage(`{"id":"M1","group_openid":"G1","content":"<@` + wantOpenID + `> 绑定区服","author":{"member_openid":"U1"},"mentions":[{"id":"` + wantOpenID + `","member_openid":"` + wantOpenID + `","is_you":true}]}`),
	})

	var first, second string
	select {
	case first = <-received:
	case <-ctx.Done():
		t.Fatal("missing first frame")
	}
	select {
	case second = <-received:
	case <-ctx.Done():
		t.Fatal("missing second frame")
	}
	if !strings.Contains(first, `"type":"robot"`) || !strings.Contains(first, `"openid":"`+wantOpenID+`"`) {
		t.Fatalf("first frame should be ready with openid, got: %s", first)
	}
	if !strings.Contains(second, `"type":"event"`) {
		t.Fatalf("second frame should be event, got: %s", second)
	}
	if store.OpenID() != wantOpenID {
		t.Fatalf("saved openid = %q, want %q", store.OpenID(), wantOpenID)
	}

	cancel()
	<-done
}

func TestHandleReportsGroupNameAndPreservesItOnDelete(t *testing.T) {
	frames := make(chan wire.Event, 4)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(w, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()

		for {
			var frame wire.Event
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			frames <- frame
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	dataPath := filepath.Join(dir, "data.json")
	roster, err := book.Open(dataPath, "102134274")
	if err != nil {
		t.Fatal(err)
	}
	roster.Touch("G1")
	roster.Describe("G1", "测试群", 12)

	sub, err := qq.Subscribe([]string{"GROUP_AT_MESSAGE_CREATE", "GROUP_DEL_ROBOT"})
	if err != nil {
		t.Fatal(err)
	}
	down := wire.New(wire.Options{
		URL:   "ws" + strings.TrimPrefix(server.URL, "http"),
		BotID: "4013755093",
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r := &Relay{
		ctx:     ctx,
		appID:   "102134274",
		sub:     sub,
		book:    roster,
		credits: book.NewCredits(),
		down:    down,
	}
	// 预先标记 G_NEW 在冷却期，避免异步回查访问空 client。
	r.retryAfter = map[string]time.Time{"info:G_NEW": time.Now().Add(time.Minute)}

	r.Handle(&qq.Payload{
		Type: "GROUP_AT_MESSAGE_CREATE",
		Data: json.RawMessage(`{"id":"M1","group_openid":"G1","author":{"id":"U1","username":"小明"},"content":"hello"}`),
	})
	r.Handle(&qq.Payload{
		Type: "GROUP_AT_MESSAGE_CREATE",
		Data: json.RawMessage(`{"id":"M2","group_openid":"G_NEW","author":{"id":"U2","username":"小红"},"content":"hi"}`),
	})
	r.Handle(&qq.Payload{
		Type: "GROUP_DEL_ROBOT",
		Data: json.RawMessage(`{"group_openid":"G1","op_member_openid":"U1"}`),
	})
	r.jobs.Wait()

	done := make(chan struct{})
	go func() {
		down.Run(ctx, time.Millisecond)
		close(done)
	}()

	readData := func() map[string]json.RawMessage {
		t.Helper()
		select {
		case frame := <-frames:
			var data map[string]json.RawMessage
			if err := json.Unmarshal(frame.Payload.Data, &data); err != nil {
				t.Fatal(err)
			}
			return data
		case <-ctx.Done():
			t.Fatal("timed out waiting for event")
			return nil
		}
	}

	first := readData()
	if string(first["group_name"]) != `"测试群"` {
		t.Fatalf("known group message missing group_name: %v", first)
	}
	second := readData()
	if _, exists := second["group_name"]; exists {
		t.Fatalf("unknown group message should omit group_name: %v", second)
	}
	third := readData()
	if string(third["group_name"]) != `"测试群"` {
		t.Fatalf("GROUP_DEL_ROBOT lost group_name before removal: %v", third)
	}

	// G1 移除和 G_NEW 新增都应已直接落盘。
	loaded, err := book.Open(dataPath, "102134274")
	if err != nil {
		t.Fatal(err)
	}
	list := loaded.List()
	if len(list) != 1 || list[0].OpenID != "G_NEW" {
		t.Fatalf("unexpected persisted groups: %+v", list)
	}

	cancel()
	<-done
}

func TestHandleBotMessagesConfig(t *testing.T) {
	for _, allow := range []bool{false, true} {
		name := "ignore"
		if allow {
			name = "forward"
		}
		t.Run(name, func(t *testing.T) {
			frames := make(chan wire.Event, 2)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				conn, err := upgrader.Upgrade(w, request, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()

				for {
					var frame wire.Event
					if err := conn.ReadJSON(&frame); err != nil {
						return
					}
					frames <- frame
				}
			}))
			defer server.Close()

			dir := t.TempDir()
			logs.Setup("info", dir, 0)
			t.Cleanup(func() { logs.Setup("info", "", 0) })

			sub, err := qq.Subscribe([]string{"GROUP_MESSAGE_CREATE"})
			if err != nil {
				t.Fatal(err)
			}
			store, err := book.Open(filepath.Join(dir, "data.json"), "app")
			if err != nil {
				t.Fatal(err)
			}
			store.Touch("G1")
			store.Describe("G1", "测试群", 5)

			down := wire.New(wire.Options{
				URL:   "ws" + strings.TrimPrefix(server.URL, "http"),
				BotID: "100",
			}, nil)
			r := &Relay{
				appID:       "app",
				botMessages: allow,
				sub:         sub,
				book:        store,
				credits:     book.NewCredits(),
				down:        down,
			}

			r.Handle(&qq.Payload{
				Type: "GROUP_MESSAGE_CREATE",
				Data: json.RawMessage(`{"id":"M_BOT","group_openid":"G1","content":"机器人回复","author":{"id":"B1","bot":true,"username":"萌萌"}}`),
			})
			r.Handle(&qq.Payload{
				Type: "GROUP_MESSAGE_CREATE",
				Data: json.RawMessage(`{"id":"M_USER","group_openid":"G1","content":"真人说话","author":{"id":"U1","bot":false,"username":"小明"}}`),
			})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				down.Run(ctx, time.Millisecond)
				close(done)
			}()

			readID := func() string {
				t.Helper()
				select {
				case frame := <-frames:
					var body struct {
						ID string `json:"id"`
					}
					if err := json.Unmarshal(frame.Payload.Data, &body); err != nil {
						t.Fatal(err)
					}
					return body.ID
				case <-ctx.Done():
					t.Fatal("timed out waiting for forwarded event")
					return ""
				}
			}

			if !allow {
				if got := readID(); got != "M_USER" {
					t.Fatalf("first forwarded message = %q, want M_USER", got)
				}
				if seq := r.credits.Stamp("groups", "G1", "M_BOT"); seq != 0 {
					t.Fatalf("ignored bot message recorded credit seq=%d", seq)
				}
			} else {
				if got := readID(); got != "M_BOT" {
					t.Fatalf("first forwarded message = %q, want M_BOT", got)
				}
				if got := readID(); got != "M_USER" {
					t.Fatalf("second forwarded message = %q, want M_USER", got)
				}
				if seq := r.credits.Stamp("groups", "G1", "M_BOT"); seq != 1 {
					t.Fatalf("allowed bot message credit seq=%d, want 1", seq)
				}
			}

			cancel()
			<-done
			logs.Close()

			raw, err := os.ReadFile(filepath.Join(dir, time.Now().Format("2006-01-02")+".log"))
			if err != nil {
				t.Fatal(err)
			}
			hasBotLog := strings.Contains(string(raw), "[机器人] 萌萌(B1)")
			if hasBotLog != allow {
				t.Fatalf("info log has bot tag = %v, want %v:\n%s", hasBotLog, allow, raw)
			}
		})
	}
}
