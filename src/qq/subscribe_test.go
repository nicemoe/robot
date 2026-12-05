package qq

import "testing"

func TestSubscribeOrsIntents(t *testing.T) {
	// 一个位覆盖一整组事件，所以同组的多个事件 OR 出来还是那一个位
	sub, err := Subscribe([]string{
		"GROUP_AT_MESSAGE_CREATE",
		"C2C_MESSAGE_CREATE",
		"INTERACTION_CREATE",
	})
	if err != nil {
		t.Fatal(err)
	}

	if want := IntentGroupAndC2C | IntentInteraction; sub.Intents != want {
		t.Errorf("intents = 0x%X，想要 0x%X", sub.Intents, want)
	}
}

func TestWantIsWhitelist(t *testing.T) {
	// intent 粒度粗，QQ 会把整组推过来 —— 按名字卡住没订的
	sub, err := Subscribe([]string{"GROUP_AT_MESSAGE_CREATE"})
	if err != nil {
		t.Fatal(err)
	}

	if !sub.Want("GROUP_AT_MESSAGE_CREATE") {
		t.Error("订了的事件被挡了")
	}
	// 同一个 intent 位带来的，但没订
	if sub.Want("FRIEND_ADD") {
		t.Error("没订的事件不该放行")
	}
}

func TestWantIgnoresCase(t *testing.T) {
	sub, err := Subscribe([]string{"group_at_message_create"})
	if err != nil {
		t.Fatal(err)
	}
	if !sub.Want("GROUP_AT_MESSAGE_CREATE") {
		t.Error("配置里写小写也该认")
	}
}

func TestRejectsUnknownName(t *testing.T) {
	// 拼错比静默收不到强 —— 后者能查一下午
	if _, err := Subscribe([]string{"GROUP_AT_MESSAGE_CREAT"}); err == nil {
		t.Error("拼错的事件名该报错")
	}
}

func TestRejectsEmpty(t *testing.T) {
	if _, err := Subscribe(nil); err == nil {
		t.Error("一个都没订该报错")
	}
}

func TestTableCoversTheThreeIntents(t *testing.T) {
	// 表里不该混进频道那套：robot 只管群聊和单聊
	allowed := map[int]bool{
		IntentGroupMember: true, IntentGroupAndC2C: true,
		IntentInteraction: true,
	}

	for name, intent := range table {
		if !allowed[intent] {
			t.Errorf("%s 的 intent 是 0x%X，不在群聊/单聊那三个位里", name, intent)
		}
	}
	for _, removed := range []string{"MESSAGE_AUDIT_PASS", "MESSAGE_AUDIT_REJECT"} {
		if _, ok := table[removed]; ok {
			t.Errorf("频道事件 %s 不应保留在表里", removed)
		}
	}
	for _, added := range []string{"GROUP_MSG_REJECT", "GROUP_MSG_RECEIVE", "C2C_MSG_REJECT", "C2C_MSG_RECEIVE"} {
		if table[added] != IntentGroupAndC2C {
			t.Errorf("%s 的 intent = 0x%X，该是 0x%X", added, table[added], IntentGroupAndC2C)
		}
	}
}

func TestGroupMemberEventsUseBit24(t *testing.T) {
	// 这三个在官方的 intents 汇总页上没有，只在各自的事件文档页里写着 1<<24。
	// 算成 1<<25 的话，订了也永远收不到
	for _, name := range []string{
		"GROUP_MEMBER_ADD", "GROUP_MEMBER_REMOVE", "GROUP_JOIN_REQUEST",
	} {
		if table[name] != IntentGroupMember {
			t.Errorf("%s 的 intent = 0x%X，该是 0x%X", name, table[name], IntentGroupMember)
		}
	}
}
