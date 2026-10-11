package book

import (
	"testing"
	"time"
)

func TestTakeCountsDown(t *testing.T) {
	// 官方定的：同一条最多回 5 次，第 6 次只能退回主动消息
	credits := NewCredits()
	credits.Message("groups", "G", "M1")

	for want := 1; want <= groupLimit; want++ {
		msgID, _, seq := credits.Take("G")
		if msgID != "M1" || seq != want {
			t.Fatalf("第 %d 次拿到 msg_id=%q seq=%d", want, msgID, seq)
		}
	}

	if msgID, eventID, seq := credits.Take("G"); msgID != "" || eventID != "" || seq != 0 {
		t.Errorf("第 %d 次该退回主动消息，却拿到 %q/%q/%d", groupLimit+1, msgID, eventID, seq)
	}
}

func TestNewMessageResetsBudget(t *testing.T) {
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	for i := 0; i < groupLimit; i++ {
		credits.Take("G")
	}

	// 来了新消息，额度重新开始
	credits.Message("groups", "G", "M2")
	msgID, _, seq := credits.Take("G")
	if msgID != "M2" || seq != 1 {
		t.Errorf("新消息之后拿到 %q seq=%d", msgID, seq)
	}
}

func TestPrivateHasItsOwnBudget(t *testing.T) {
	// 官方给单聊的是 60 分钟 / 4 次，跟群聊的 5 分钟 / 5 次不是一套
	credits := NewCredits()
	credits.Message("users", "U", "M1")

	for want := 1; want <= privateLimit; want++ {
		if _, _, seq := credits.Take("U"); seq != want {
			t.Fatalf("第 %d 次拿到 seq=%d", want, seq)
		}
	}
	if _, _, seq := credits.Take("U"); seq != 0 {
		t.Errorf("单聊第 %d 次该退回主动消息，却拿到 seq=%d", privateLimit+1, seq)
	}
}

func TestExpiredCredentialIsRefused(t *testing.T) {
	// 拿一个过期的凭据去发必然失败，不如直接说没有
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	credits.latest["G"].when = time.Now().Add(-groupWindow - time.Second)

	if msgID, _, _ := credits.Take("G"); msgID != "" {
		t.Errorf("过期了还给凭据: %q", msgID)
	}
}

func TestEventIDWorksAsCredential(t *testing.T) {
	// 通知类事件没有 msg_id，凭据是最外层的 event_id
	credits := NewCredits()
	credits.Event("groups", "G", "E1")

	msgID, eventID, seq := credits.Take("G")
	if msgID != "" || eventID != "E1" || seq != 1 {
		t.Errorf("拿到 %q/%q/%d，想要 \"\"/E1/1", msgID, eventID, seq)
	}
}

func TestEmptyInputIsIgnored(t *testing.T) {
	// 空的会话或凭据记进去，后面取出来是个发不出去的东西
	credits := NewCredits()
	credits.Message("groups", "", "M1")
	credits.Message("groups", "G", "")
	credits.Event("groups", "G", "")

	if msgID, eventID, _ := credits.Take("G"); msgID != "" || eventID != "" {
		t.Errorf("空输入被记下了: %q/%q", msgID, eventID)
	}
}

func TestLeftDoesNotConsume(t *testing.T) {
	// 只看不动。看一眼就少一次的话，做推送的没法先问再决定
	credits := NewCredits()
	credits.Message("groups", "G", "M1")

	for i := 0; i < 3; i++ {
		if left, _ := credits.Left("G"); left != groupLimit {
			t.Fatalf("第 %d 次看，剩 %d 次，该还是 %d", i+1, left, groupLimit)
		}
	}

	credits.Take("G")
	if left, _ := credits.Left("G"); left != groupLimit-1 {
		t.Errorf("用掉一次之后剩 %d，该是 %d", left, groupLimit-1)
	}
}

func TestLeftOnUnknownScene(t *testing.T) {
	credits := NewCredits()
	if left, expires := credits.Left("没见过"); left != 0 || !expires.IsZero() {
		t.Errorf("没见过的会话给了 left=%d expires=%v", left, expires)
	}
}

func TestSweepDropsExpired(t *testing.T) {
	// 不清的话，待过的每个会话都会留一条，一直涨到进程重启
	credits := NewCredits()
	credits.Message("groups", "旧", "M1")
	credits.Message("groups", "新", "M2")
	credits.latest["旧"].when = time.Now().Add(-groupWindow - time.Second)

	credits.Sweep()

	if _, ok := credits.latest["旧"]; ok {
		t.Error("过期的没清掉")
	}
	if _, ok := credits.latest["新"]; !ok {
		t.Error("没过期的被误清了")
	}
}

func TestSweepRespectsPrivateWindow(t *testing.T) {
	// 单聊窗口是 60 分钟，别拿群聊的 5 分钟去清它
	credits := NewCredits()
	credits.Message("users", "U", "M1")
	credits.latest["U"].when = time.Now().Add(-groupWindow - time.Minute)

	credits.Sweep()

	if _, ok := credits.latest["U"]; !ok {
		t.Error("单聊凭据按群聊窗口被清掉了")
	}
}

func TestSweepAlsoDropsByID(t *testing.T) {
	// byID 比 latest 长：一个会话每来一条新消息就往里加一张，旧的不会被顶掉。
	// 只扫 latest 的话，每条消息留一份凭据，长跑就是内存泄漏
	credits := NewCredits()
	for _, id := range []string{"M1", "M2", "M3"} {
		credits.Message("groups", "G", id)
	}

	if len(credits.byID) != 3 {
		t.Fatalf("三条消息该留三张凭据，留了 %d", len(credits.byID))
	}
	if len(credits.latest) != 1 {
		t.Fatalf("一个会话只留最新那张，留了 %d", len(credits.latest))
	}

	for _, id := range []string{"M1", "M2"} {
		credits.byID[id].when = time.Now().Add(-groupWindow - time.Second)
	}
	credits.Sweep()

	if len(credits.byID) != 1 {
		t.Errorf("过期的两张没清掉，byID 还剩 %d", len(credits.byID))
	}
	if _, ok := credits.byID["M3"]; !ok {
		t.Error("没过期的那张被误清了")
	}
}

func TestSweepKeepsBackendReplyableCredential(t *testing.T) {
	// 群里来了新消息，旧那条就不是 latest 了 —— 但后端可能还在回它
	// （处理得慢），窗口没过就不能扫掉
	credits := NewCredits()
	credits.Message("groups", "G", "后端手上那条")
	credits.Message("groups", "G", "群里的新消息")

	credits.Sweep()

	if credits.Stamp("后端手上那条") == 0 {
		t.Error("旧凭据被扫掉了，后端回它就只能走主动消息")
	}
}

func TestDuplicateCredentialPreservesBudget(t *testing.T) {
	for _, event := range []bool{false, true} {
		credits := NewCredits()
		remember := credits.Message
		if event {
			remember = credits.Event
		}
		remember("groups", "G", "M1")
		original := credits.byID["M1"]
		original.when = time.Now().Add(-time.Minute)
		when := original.when
		for want := 1; want <= groupLimit; want++ {
			remember("groups", "G", "M1")
			if seq := credits.Stamp("M1"); seq != want {
				t.Fatalf("event=%v: seq=%d, want %d", event, seq, want)
			}
		}
		remember("groups", "G", "M1")
		if seq := credits.Stamp("M1"); seq != 0 {
			t.Fatalf("event=%v: exhausted credential returned seq=%d", event, seq)
		}
		if credits.byID["M1"] != original || !original.when.Equal(when) {
			t.Fatalf("event=%v: duplicate replaced or refreshed credential", event)
		}
	}
}

func TestDuplicateOldMessageKeepsLatest(t *testing.T) {
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	credits.Stamp("M1")
	credits.Message("groups", "G", "M2")
	credits.Message("groups", "G", "M1")
	if msgID, _, seq := credits.Take("G"); msgID != "M2" || seq != 1 {
		t.Fatalf("latest = %q/%d, want M2/1", msgID, seq)
	}
	if seq := credits.Stamp("M1"); seq != 2 {
		t.Fatalf("old message seq=%d, want 2", seq)
	}
}
