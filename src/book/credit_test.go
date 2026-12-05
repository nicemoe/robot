package book

import (
	"testing"
	"time"
)

func TestTakeCountsDown(t *testing.T) {
	// 普通群每条消息分配 5 个回复序号。
	credits := NewCredits()
	credits.Message("groups", "G", "M1")

	for want := 1; want <= groupLimit; want++ {
		msgID, _, seq := credits.Take("groups", "G")
		if msgID != "M1" || seq != want {
			t.Fatalf("第 %d 次拿到 msg_id=%q seq=%d", want, msgID, seq)
		}
	}

	if msgID, eventID, seq := credits.Take("groups", "G"); msgID != "" || eventID != "" || seq != 0 {
		t.Errorf("第 %d 次该退回主动消息，却拿到 %q/%q/%d", groupLimit+1, msgID, eventID, seq)
	}
}

func TestGroupReplyLimits(t *testing.T) {
	cases := []struct {
		name  string
		kind  string
		scene string
		event bool
		limit int
	}{
		{"configured group message", "groups", "G50", false, 50},
		{"ordinary group message", "groups", "G5", false, 5},
		{"configured group event", "groups", "G50", true, 5},
		{"private message", "users", "G50", false, 4},
	}
	for _, one := range cases {
		t.Run(one.name, func(t *testing.T) {
			credits := NewCredits("G50")
			if one.event {
				credits.Event(one.kind, one.scene, "credential")
			} else {
				credits.Message(one.kind, one.scene, "credential")
			}
			if left, _ := credits.Left(one.kind, one.scene); left != one.limit {
				t.Fatalf("left=%d, want %d", left, one.limit)
			}
			if seq := credits.Stamp(one.kind, one.scene, "credential"); seq != 1 {
				t.Fatalf("first seq=%d, want 1", seq)
			}
			for want := 2; want <= one.limit; want++ {
				if _, _, seq := credits.Take(one.kind, one.scene); seq != want {
					t.Fatalf("seq=%d, want %d", seq, want)
				}
			}
			if _, _, seq := credits.Take(one.kind, one.scene); seq != 0 {
				t.Errorf("issued seq=%d after %d replies", seq, one.limit)
			}
			if left, _ := credits.Left(one.kind, one.scene); left != 0 {
				t.Errorf("left=%d after %d replies", left, one.limit)
			}
		})
	}
}

func TestNewMessageResetsBudget(t *testing.T) {
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	for i := 0; i < groupLimit; i++ {
		credits.Take("groups", "G")
	}

	// 来了新消息，额度重新开始
	credits.Message("groups", "G", "M2")
	msgID, _, seq := credits.Take("groups", "G")
	if msgID != "M2" || seq != 1 {
		t.Errorf("新消息之后拿到 %q seq=%d", msgID, seq)
	}
}

func TestPrivateHasItsOwnBudget(t *testing.T) {
	credits := NewCredits()
	credits.Message("users", "U", "M1")

	for want := 1; want <= privateLimit; want++ {
		if _, _, seq := credits.Take("users", "U"); seq != want {
			t.Fatalf("第 %d 次拿到 seq=%d", want, seq)
		}
	}
	if _, _, seq := credits.Take("users", "U"); seq != 0 {
		t.Errorf("单聊第 %d 次该退回主动消息，却拿到 seq=%d", privateLimit+1, seq)
	}
}

func TestKindsAreIsolatedForSameScene(t *testing.T) {
	credits := NewCredits()
	credits.Message("groups", "SAME", "GM1")
	credits.Message("users", "SAME", "UM1")

	if msgID, _, seq := credits.Take("groups", "SAME"); msgID != "GM1" || seq != 1 {
		t.Fatalf("groups got %q/%d", msgID, seq)
	}
	if msgID, _, seq := credits.Take("users", "SAME"); msgID != "UM1" || seq != 1 {
		t.Fatalf("users got %q/%d", msgID, seq)
	}
}

func TestShortEventDoesNotOverwriteValidMessage(t *testing.T) {
	credits := NewCredits("G50")
	credits.Message("groups", "G50", "M1")
	credits.Event("groups", "G50", "E1")

	if msgID, eventID, seq := credits.Take("groups", "G50"); msgID != "M1" || eventID != "" || seq != 1 {
		t.Fatalf("short event overwrote message: msg=%q event=%q seq=%d", msgID, eventID, seq)
	}
	// 显式指定 E1 仍然可用
	if seq := credits.Stamp("groups", "G50", "E1"); seq != 1 {
		t.Fatalf("event credential should still be stampable: seq=%d", seq)
	}
}

func TestEventReplacesExhaustedMessage(t *testing.T) {
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	for i := 0; i < groupLimit; i++ {
		credits.Take("groups", "G")
	}
	credits.Event("groups", "G", "E1")

	if msgID, eventID, seq := credits.Take("groups", "G"); msgID != "" || eventID != "E1" || seq != 1 {
		t.Fatalf("expected E1 after M1 exhausted: msg=%q event=%q seq=%d", msgID, eventID, seq)
	}
}

func TestGroupMessageCanBeBorrowedWithinAnHour(t *testing.T) {
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	receivedAt := time.Now().Add(-30 * time.Minute)
	credits.byID["M1"].when = receivedAt
	credits.Sweep()

	left, expiresAt := credits.Left("groups", "G")
	wantExpiry := receivedAt.Add(time.Hour)
	if left != groupLimit || !expiresAt.Equal(wantExpiry) {
		t.Fatalf("left=%d expires=%v, want %d at %v", left, expiresAt, groupLimit, wantExpiry)
	}
	if msgID, _, seq := credits.Take("groups", "G"); msgID != "M1" || seq != 1 {
		t.Errorf("borrowed msg_id=%q seq=%d, want M1/1", msgID, seq)
	}
}

func TestExpiredCredentialIsRefused(t *testing.T) {
	// 拿一个过期的凭据去发必然失败，不如直接说没有
	credits := NewCredits()
	credits.Message("groups", "G", "M1")
	credits.latest[sceneKey{kind: "groups", scene: "G"}].when = time.Now().Add(-groupMessageWindow - time.Second)

	if msgID, _, _ := credits.Take("groups", "G"); msgID != "" {
		t.Errorf("过期了还给凭据: %q", msgID)
	}
	if left, expires := credits.Left("groups", "G"); left != 0 || !expires.IsZero() {
		t.Errorf("过期后 Left 不应返回过去时间: left=%d expires=%v", left, expires)
	}
}

func TestEventIDWorksAsCredential(t *testing.T) {
	// 通知类事件没有 msg_id，凭据是最外层的 event_id
	credits := NewCredits()
	credits.Event("groups", "G", "E1")

	msgID, eventID, seq := credits.Take("groups", "G")
	if msgID != "" || eventID != "E1" || seq != 1 {
		t.Errorf("拿到 %q/%q/%d，想要 \"\"/E1/1", msgID, eventID, seq)
	}

	credits.byID["E1"].when = time.Now().Add(-6 * time.Minute)
	if _, eventID, seq := credits.Take("groups", "G"); eventID != "" || seq != 0 {
		t.Errorf("borrowed expired event_id=%q seq=%d", eventID, seq)
	}
}

func TestEmptyInputIsIgnored(t *testing.T) {
	// 空的会话或凭据记进去，后面取出来是个发不出去的东西
	credits := NewCredits()
	credits.Message("groups", "", "M1")
	credits.Message("groups", "G", "")
	credits.Event("groups", "G", "")

	if msgID, eventID, _ := credits.Take("groups", "G"); msgID != "" || eventID != "" {
		t.Errorf("空输入被记下了: %q/%q", msgID, eventID)
	}
}

func TestLeftDoesNotConsume(t *testing.T) {
	// 只看不动。看一眼就少一次的话，做推送的没法先问再决定
	credits := NewCredits()
	credits.Message("groups", "G", "M1")

	for i := 0; i < 3; i++ {
		if left, _ := credits.Left("groups", "G"); left != groupLimit {
			t.Fatalf("第 %d 次看，剩 %d 次，该还是 %d", i+1, left, groupLimit)
		}
	}

	credits.Take("groups", "G")
	if left, _ := credits.Left("", "G"); left != groupLimit-1 {
		t.Errorf("用掉一次之后剩 %d，该是 %d", left, groupLimit-1)
	}
}

func TestLeftOnUnknownScene(t *testing.T) {
	credits := NewCredits()
	if left, expires := credits.Left("", "没见过"); left != 0 || !expires.IsZero() {
		t.Errorf("没见过的会话给了 left=%d expires=%v", left, expires)
	}
}

func TestSweepDropsExpired(t *testing.T) {
	// 不清的话，待过的每个会话都会留一条，一直涨到进程重启
	credits := NewCredits()
	credits.Message("groups", "旧", "M1")
	credits.Message("groups", "新", "M2")
	credits.latest[sceneKey{kind: "groups", scene: "旧"}].when = time.Now().Add(-groupMessageWindow - time.Second)

	credits.Sweep()

	if _, ok := credits.latest[sceneKey{kind: "groups", scene: "旧"}]; ok {
		t.Error("过期的没清掉")
	}
	if _, ok := credits.latest[sceneKey{kind: "groups", scene: "新"}]; !ok {
		t.Error("没过期的被误清了")
	}
}

func TestSweepRespectsPrivateWindow(t *testing.T) {
	credits := NewCredits()
	credits.Message("users", "U", "M1")
	credits.latest[sceneKey{kind: "users", scene: "U"}].when = time.Now().Add(-30 * time.Minute)

	credits.Sweep()

	if _, ok := credits.latest[sceneKey{kind: "users", scene: "U"}]; !ok {
		t.Error("未过期的单聊凭据被清掉了")
	}
}

func TestSweepAlsoDropsByID(t *testing.T) {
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
		credits.byID[id].when = time.Now().Add(-groupMessageWindow - time.Second)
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
	credits := NewCredits()
	credits.Message("groups", "G", "后端手上那条")
	credits.byID["后端手上那条"].when = time.Now().Add(-30 * time.Minute)
	credits.Message("groups", "G", "群里的新消息")

	credits.Sweep()

	if credits.Stamp("groups", "G", "后端手上那条") == 0 {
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
			if seq := credits.Stamp("groups", "G", "M1"); seq != want {
				t.Fatalf("event=%v: seq=%d, want %d", event, seq, want)
			}
		}
		remember("groups", "G", "M1")
		if seq := credits.Stamp("groups", "G", "M1"); seq != 0 {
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
	credits.Stamp("groups", "G", "M1")
	credits.Message("groups", "G", "M2")
	credits.Message("groups", "G", "M1")
	if msgID, _, seq := credits.Take("groups", "G"); msgID != "M2" || seq != 1 {
		t.Fatalf("latest = %q/%d, want M2/1", msgID, seq)
	}
	if seq := credits.Stamp("groups", "G", "M1"); seq != 2 {
		t.Fatalf("old message seq=%d, want 2", seq)
	}
}
