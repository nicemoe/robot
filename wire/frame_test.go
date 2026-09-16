package wire

import (
	"encoding/json"
	"strings"
	"testing"

	"robot/qq"
)

func TestEventCarriesPayloadVerbatim(t *testing.T) {
	// 透传的全部意义就在这条：QQ 给什么，后端看到什么，一个字节不差
	body := `{"id":"ROBOT1.0_x","content":"喂","没建模的新字段":123}`
	frame := &qq.Payload{
		ID: "event-1", OP: 0, Seq: 42,
		Type: "GROUP_AT_MESSAGE_CREATE",
		Data: json.RawMessage(body),
	}

	raw, err := json.Marshal(NewEvent(frame))
	if err != nil {
		t.Fatal(err)
	}

	var back struct {
		Type    string `json:"type"`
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
