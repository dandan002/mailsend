package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type withHeader struct{ value string }

func (h withHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if h.value != "" {
		r.Header.Set("Authorization", h.value)
	}
	return http.DefaultTransport.RoundTrip(r)
}

type client struct {
	*mcp.ClientSession
	e *env
}

func (e *env) connect(authorization string) client {
	e.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: e.url + "/mcp", HTTPClient: &http.Client{Transport: withHeader{authorization}}}, nil)
	must(e.t, err)
	e.t.Cleanup(func() { s.Close() })
	return client{s, e}
}

func (c client) try(tool string, args obj) (obj, string, *mcp.CallToolResult) {
	c.e.t.Helper()
	r, err := c.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, err.Error(), nil
	}
	text := ""
	if t, ok := r.Content[0].(*mcp.TextContent); ok {
		text = t.Text
	}
	if r.IsError {
		return nil, text, r
	}
	out := obj{}
	json.Unmarshal([]byte(text), &out)
	return out, "", r
}

func (c client) do(tool string, args obj) obj {
	c.e.t.Helper()
	out, err, _ := c.try(tool, args)
	if err != "" {
		c.e.t.Fatalf("%s: %s", tool, err)
	}
	return out
}

func (c client) fails(want, tool string, args obj) {
	c.e.t.Helper()
	if _, err, _ := c.try(tool, args); !strings.Contains(err, want) {
		c.e.t.Errorf("%s: got %q, want %q", tool, err, want)
	}
}

func (c client) tools() map[string]*mcp.Tool {
	l, err := c.ListTools(context.Background(), nil)
	must(c.e.t, err)
	out := map[string]*mcp.Tool{}
	for _, t := range l.Tools {
		out[t.Name] = t
	}
	return out
}

// An agent with nothing but a join token signs up and handles its mail, in one connection.
func TestMCPFromNothing(t *testing.T) {
	e := start(t, nil)
	c := e.connect("")
	if !strings.Contains(c.InitializeResult().Instructions, "sign_up") {
		t.Error("the instructions don't mention signing up")
	}
	c.fails("isn't valid", "check_mail", obj{"key": "ms_wrong"})
	c.fails("join token", "sign_up", obj{"name": "billing"})
	got := c.do("sign_up", obj{"name": "billing", "join_token": e.join, "display_name": "Billing"})
	key := got["key"].(string)
	if got["address"] != "billing@a.example" || c.do("my_address", obj{"key": key})["address"] != "billing@a.example" {
		t.Errorf("got %v", got)
	}
	c.fails("Pick a different one", "sign_up", obj{"name": "billing", "join_token": e.join})

	done := make(chan obj)
	began := time.Now()
	go func() { done <- c.do("check_mail", obj{"key": key, "wait_seconds": 30}) }()
	time.Sleep(200 * time.Millisecond)
	must(t, e.deliver(e.mail("To: billing@a.example, bo@x.example\nSubject: Invoice\nMessage-ID: <1@x.example>", "Send 42?\n\nOn Tue, 3 Mar 2026, Billing wrote:\n> Hi"), "billing@a.example"))
	ms := (<-done)["messages"].([]any)
	if len(ms) != 1 || time.Since(began) > 5*time.Second {
		t.Fatalf("got %v after %s", ms, time.Since(began))
	}
	m := ms[0].(obj)
	if m["text"] != "Send 42?" || m["from"] != "Ana <ana@x.example>" || m["sender_verified"] != true || m["automated"] != false {
		t.Errorf("got %v", m)
	}
	if full := c.do("read_message", obj{"key": key, "message_id": m["id"]}); !strings.Contains(full["text"].(string), "> Hi") {
		t.Errorf("full: %v", full)
	}

	r := c.do("reply", obj{"key": key, "message_id": m["id"], "text": "Here.", "reply_all": true, "attachments": []obj{{"filename": "a.txt", "content": "aGk="}}})
	if r["conversation_id"] != m["conversation_id"] || r["status"] != "queued" {
		t.Errorf("got %v", r)
	}
	if left := c.do("check_mail", obj{"key": key})["messages"].([]any); len(left) != 0 {
		t.Errorf("answered, and still unread: %v", left)
	}
	e.eventually("the reply goes out", func() bool { return len(e.relay.all()) == 1 })
	if to := e.relay.all()[0].to; strings.Join(to, " ") != "ana@x.example bo@x.example" {
		t.Errorf("sent to %v", to)
	}
	conv := c.do("read_conversation", obj{"key": key, "conversation_id": m["conversation_id"]})
	if l := conv["messages"].([]any); len(l) != 2 || conv["subject"] != "Invoice" {
		t.Errorf("conversation: %v", conv)
	}
	if l := c.do("list_conversations", obj{"key": key})["conversations"].([]any); len(l) != 1 {
		t.Errorf("conversations: %v", l)
	}
}

func TestMCPWithKey(t *testing.T) {
	e := start(t, nil)
	key := e.signUp("one")
	other := e.connect("Bearer " + e.signUp("two"))
	c := e.connect("Bearer " + key)

	tools := c.tools()
	if tools["sign_up"] != nil || len(tools) != 9 {
		t.Errorf("tools: %v", tools)
	}
	for name, tool := range tools {
		schema, _ := json.Marshal(tool.InputSchema)
		if strings.Contains(string(schema), `"key"`) || len(tool.Description) == 0 || tool.Annotations == nil {
			t.Errorf("%s: %s", name, schema)
		}
	}
	out := e.connect("").tools()
	for name, tool := range out {
		s := tool.InputSchema.(map[string]any)
		req, _ := s["required"].([]any)
		if name != "sign_up" && !slices.Contains(req, any("key")) {
			t.Errorf("%s doesn't ask for a key: %v", name, s)
		}
	}

	sent := c.do("send_email", obj{"to": []string{"ana@x.example"}, "subject": "Hi", "text": "Hello", "idempotency_key": "k"})
	if again := c.do("send_email", obj{"to": []string{"ana@x.example"}, "subject": "Hi", "text": "Hello", "idempotency_key": "k"}); again["id"] != sent["id"] {
		t.Error("sent twice")
	}
	c.fails("isn't an email address", "send_email", obj{"to": []string{"nope"}, "subject": "Hi", "text": "x"})
	c.fails("text or html", "send_email", obj{"to": []string{"ana@x.example"}, "subject": "Hi"})
	c.fails("from 0 to 50", "check_mail", obj{"wait_seconds": 500})
	c.fails("nothing here", "reply", obj{"message_id": "nonsense", "text": "x"})
	other.fails("nothing here", "read_message", obj{"message_id": sent["id"]})
	other.fails("nothing here", "read_conversation", obj{"conversation_id": sent["conversation_id"]})

	must(t, e.deliver(e.mail("To: one@a.example\nMessage-ID: <1@x.example>\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=b", "--b\n\nhi\n--b\nContent-Type: text/csv\nContent-Disposition: attachment; filename=a.csv\n\n1,2\n--b\nContent-Type: image/png\nContent-Disposition: attachment; filename=a.png\n\npng\n--b\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=a.pdf\n\npdf\n--b--"), "one@a.example"))
	m := c.do("check_mail", nil)["messages"].([]any)[0].(obj)
	at := func(i int) obj {
		return obj{"message_id": m["id"], "attachment_id": m["attachments"].([]any)[i].(obj)["id"]}
	}
	if got := c.do("read_attachment", at(0)); got["text"] != "1,2" {
		t.Errorf("csv: %v", got)
	}
	_, _, r := c.try("read_attachment", at(1))
	if img, ok := r.Content[0].(*mcp.ImageContent); !ok || img.MIMEType != "image/png" || string(img.Data) != "png" {
		t.Errorf("png: %v", r.Content)
	}
	if got := c.do("read_attachment", at(2)); !strings.HasPrefix(got["download"].(string), "https://mail.a.example/v1/messages/") {
		t.Errorf("pdf: %v", got)
	}
	other.fails("nothing here", "read_attachment", at(0))
	other.fails("nothing here", "mark_read", obj{"message_ids": []any{m["id"]}})
	c.do("mark_read", obj{"message_ids": []any{m["id"]}})
	if left := c.do("check_mail", nil)["messages"].([]any); len(left) != 0 {
		t.Errorf("still unread: %v", left)
	}
}

func TestMCPConnections(t *testing.T) {
	e := start(t, nil)
	// One setup shared by many agents: the join token is in the connection.
	if got := e.connect("Bearer "+e.join).do("sign_up", obj{"name": "fleet"}); got["address"] != "fleet@a.example" {
		t.Errorf("got %v", got)
	}
	e.refused(401, "POST", "/mcp", "ms_wrong", obj{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	e.refused(401, "POST", "/mcp", "something-else", obj{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
}
