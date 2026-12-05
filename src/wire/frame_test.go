package wire

import (
	"encoding/json"
	"strings"
	"testing"

	"robot/src/qq"
)

func TestEventCarriesPayloadVerbatim(t *testing.T) {
	body := `{"id":"ROBOT1.0_x","content":"喂","group_openid":"group",` +
		`"author":{"member_nickname":"群名片","avatar":"https://example.com/avatar.png"},` +
		`"union_group_openid":"union-group","没建模的新字段":123}`
	frame := &qq.Payload{
		ID: "event-1", OP: 0, Seq: 42,
		Type: "GROUP_AT_MESSAGE_CREATE",
		Data: json.RawMessage(body),
	}

	raw, err := json.Marshal(NewEvent("102134274", frame))
	if err != nil {
		t.Fatal(err)
	}

	var back struct {
		Type    string `json:"type"`
		AppID   string `json:"app_id"`
		Payload struct {
			ID   string          `json:"id"`
			OP   int             `json:"op"`
			Seq  uint32          `json:"s"`
			Type string          `json:"t"`
			Data json.RawMessage `json:"d"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}

	if back.Type != KindEvent {
		t.Errorf("type = %q", back.Type)
	}
	if back.AppID != "102134274" {
		t.Errorf("app_id = %q", back.AppID)
	}
	// 最外层的 id 必须在：通知类事件被动回复要的 event_id 就是它
	if back.Payload.ID != "event-1" {
		t.Errorf("外层 id 丢了：%q", back.Payload.ID)
	}
	if back.Payload.Type != "GROUP_AT_MESSAGE_CREATE" || back.Payload.Seq != 42 {
		t.Errorf("t/s 不对：%q %d", back.Payload.Type, back.Payload.Seq)
	}
	if string(back.Payload.Data) != body {
		t.Errorf("d 被动过了：\n收到 %s\n原文 %s", back.Payload.Data, body)
	}
	if !strings.Contains(string(raw), "没建模的新字段") {
		t.Error("没建模的字段被吃掉了，透传就没意义了")
	}
}

func TestEventUsesNicknameForMessageAuthors(t *testing.T) {
	cases := []struct {
		kind  string
		field string
	}{
		{"GROUP_AT_MESSAGE_CREATE", "nickname"},
		{"GROUP_MESSAGE_CREATE", "nickname"},
		{"C2C_MESSAGE_CREATE", "nickname"},
		{"FRIEND_ADD", "username"},
	}
	for _, one := range cases {
		t.Run(one.kind, func(t *testing.T) {
			body := `{"author":{"username":"小明","member_nickname":"群名片","avatar":"https://example.com/avatar.png"},"union_group_openid":"union-group"}`
			original := `{"op":0,"t":"` + one.kind + `","d":` + body + `,"number":9007199254740993}`
			var frame qq.Payload
			if err := json.Unmarshal([]byte(original), &frame); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(NewEvent("app", &frame))
			if err != nil {
				t.Fatal(err)
			}
			var report struct {
				Payload struct {
					Number json.RawMessage `json:"number"`
					Data   struct {
						Author       map[string]string `json:"author"`
						UnionGroupID string            `json:"union_group_openid"`
					} `json:"d"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(raw, &report); err != nil {
				t.Fatal(err)
			}
			author := report.Payload.Data.Author
			if len(author) != 3 || author[one.field] != "小明" || author["member_nickname"] != "群名片" ||
				author["avatar"] != "https://example.com/avatar.png" {
				t.Errorf("unexpected author: %v", author)
			}
			if report.Payload.Data.UnionGroupID != "union-group" || string(report.Payload.Number) != "9007199254740993" {
				t.Errorf("event fields changed: %s", raw)
			}
			if string(frame.Data) != body {
				t.Errorf("original frame changed: %s", frame.Data)
			}
		})
	}
}

func TestEventAddsGroupNameWithoutOverwriting(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		body      string
		groupName string
		wantName  string
		wantHas   bool
		wantNick  string
	}{
		{
			name:      "group message adds group_name and normalizes nickname",
			kind:      "GROUP_AT_MESSAGE_CREATE",
			body:      `{"group_openid":"G1","author":{"username":"小明"},"content":"hi"}`,
			groupName: "测试群",
			wantName:  "测试群",
			wantHas:   true,
			wantNick:  "小明",
		},
		{
			name:      "group notification event adds group_name",
			kind:      "GROUP_DEL_ROBOT",
			body:      `{"group_openid":"G1","op_member_openid":"U1"}`,
			groupName: "测试群",
			wantName:  "测试群",
			wantHas:   true,
		},
		{
			name:      "preserves non-empty qq group_name",
			kind:      "GROUP_MESSAGE_CREATE",
			body:      `{"group_openid":"G1","group_name":"官方群名","content":"hi"}`,
			groupName: "本地群名",
			wantName:  "官方群名",
			wantHas:   true,
		},
		{
			name:      "fills empty or null qq group_name",
			kind:      "GROUP_MESSAGE_CREATE",
			body:      `{"group_openid":"G1","group_name":null,"content":"hi"}`,
			groupName: "本地群名",
			wantName:  "本地群名",
			wantHas:   true,
		},
		{
			name:      "omits group_name when unknown",
			kind:      "GROUP_AT_MESSAGE_CREATE",
			body:      `{"group_openid":"G1","content":"hi"}`,
			groupName: "",
			wantHas:   false,
		},
		{
			name:      "skips events without group_openid",
			kind:      "C2C_MESSAGE_CREATE",
			body:      `{"author":{"username":"小明"},"content":"hi"}`,
			groupName: "不应注入",
			wantHas:   false,
			wantNick:  "小明",
		},
	}

	for _, one := range cases {
		t.Run(one.name, func(t *testing.T) {
			original := `{"op":0,"t":"` + one.kind + `","d":` + one.body + `,"number":9007199254740993}`
			var frame qq.Payload
			if err := json.Unmarshal([]byte(original), &frame); err != nil {
				t.Fatal(err)
			}

			event := NewEvent("app", &frame).WithGroupName(one.groupName)
			raw, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}

			var report struct {
				Payload struct {
					Number json.RawMessage            `json:"number"`
					Data   map[string]json.RawMessage `json:"d"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(raw, &report); err != nil {
				t.Fatal(err)
			}
			if string(report.Payload.Number) != "9007199254740993" {
				t.Errorf("outer field changed: %s", raw)
			}
			gotRaw, has := report.Payload.Data["group_name"]
			if has != one.wantHas {
				t.Fatalf("has group_name = %v, want %v: %s", has, one.wantHas, raw)
			}
			if has {
				var gotName string
				if err := json.Unmarshal(gotRaw, &gotName); err != nil || gotName != one.wantName {
					t.Errorf("group_name = %s, want %q", gotRaw, one.wantName)
				}
			}
			if one.wantNick != "" {
				var author map[string]string
				if err := json.Unmarshal(report.Payload.Data["author"], &author); err != nil {
					t.Fatal(err)
				}
				if author["nickname"] != one.wantNick {
					t.Errorf("nickname = %q, want %q", author["nickname"], one.wantNick)
				}
			}
			if string(frame.Data) != one.body {
				t.Errorf("original frame changed: %s", frame.Data)
			}
		})
	}
}

func TestEchoRoundTripsAnyJSON(t *testing.T) {
	// echo 后端爱塞什么塞什么，原样回得去
	for _, echo := range []string{`"abc"`, `123`, `{"k":"v"}`, `[1,2]`} {
		out := OK(json.RawMessage(echo), &qq.Response{Status: 200})

		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var back struct {
			Echo json.RawMessage `json:"echo"`
		}
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if string(back.Echo) != echo {
			t.Errorf("echo %s 回来成了 %s", echo, back.Echo)
		}
	}
}

func TestHTTPErrorKeepsQQBody(t *testing.T) {
	// QQ 的 403 原样给过去，err_code 不能被折掉 —— 后端只能靠它判断出了什么事
	fault := `{"err_code":11253,"message":"no privilege","trace_id":"abc"}`
	out := OK(nil, &qq.Response{
		Status: 403, Body: json.RawMessage(fault), Trace: "abc",
	})

	if out.Status != 403 {
		t.Errorf("status = %d，想要 403", out.Status)
	}
	if string(out.Body) != fault {
		t.Errorf("body 被动过了：%s", out.Body)
	}
	if out.Trace != "abc" {
		t.Errorf("trace 丢了：%q", out.Trace)
	}
}

func TestFailedIsDistinguishable(t *testing.T) {
	// robot 自己没办成给 0，跟 QQ 回的状态码区分得开
	out := Failed(nil, "gateway is not connected")
	if out.Status != 0 {
		t.Errorf("status = %d，robot 自己的错该给 0", out.Status)
	}
	if !strings.Contains(string(out.Body), "gateway is not connected") {
		t.Errorf("原因丢了：%s", out.Body)
	}
}
