package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

type fakeAssistant struct{ got assistantRequest }

func (f *fakeAssistant) Ask(_ context.Context, input assistantRequest) (assistantReply, error) {
	f.got = input
	return cleanAssistantReply(assistantReply{Answer: "Tap Go online.", Steps: []string{"Open My business", "Tap Go online"},
		Actions: []assistantAction{{Label: "Go online", Target: "business_driver"}, {Label: "Bad", Target: "admin"}, {Label: "Again", Target: "business_driver"}}}), nil
}

func TestAssistantAsk(t *testing.T) {
	fake := &fakeAssistant{}
	app := fiber.New()
	app.Post("/ask", (&AssistantController{ai: fake}).Ask)
	history := make([]map[string]string, 9)
	for i := range history {
		history[i] = map[string]string{"question": "q", "answer": strings.Repeat("a", 3000)}
	}
	body, _ := json.Marshal(map[string]any{"question": "  How I go online?  ", "language": "pidgin", "role": "driver", "history": history})
	request := httptest.NewRequest("POST", "/ask", strings.NewReader(string(body))).WithContext(context.Background())
	request.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, raw)
	}
	var reply assistantReply
	_ = json.NewDecoder(resp.Body).Decode(&reply)
	if len(reply.Actions) != 1 || reply.Actions[0].Target != "business_driver" {
		t.Fatalf("only known, unique pages may be offered: %+v", reply.Actions)
	}
	if fake.got.Question != "How I go online?" || fake.got.Language != "pidgin" || fake.got.Role != "driver" {
		t.Fatalf("input not cleaned: %+v", fake.got)
	}
	if len(fake.got.History) != assistantTurnsMax || len([]rune(fake.got.History[0].Answer)) != assistantAnswerMax {
		t.Fatalf("history must be cut to the last %d short turns", assistantTurnsMax)
	}
	if !strings.Contains(assistantUserText(fake.got), "Nigerian Pidgin") {
		t.Fatal("pidgin answers are asked for")
	}
}

func TestAssistantRejectsEmptyAndOff(t *testing.T) {
	app := fiber.New()
	app.Post("/on", (&AssistantController{ai: &fakeAssistant{}}).Ask)
	app.Post("/off", (&AssistantController{}).Ask)
	req := func(path, body string) int {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		resp, _ := app.Test(r, -1)
		return resp.StatusCode
	}
	if code := req("/on", `{"question":"   "}`); code != 422 {
		t.Fatalf("empty question: %d", code)
	}
	if code := req("/off", `{"question":"hi"}`); code != 503 {
		t.Fatalf("no key: %d", code)
	}
	if !strings.Contains(assistantPrompt, "Targets you may use") {
		t.Fatal("prompt lists targets")
	}
	for _, target := range assistantTargets {
		if !strings.Contains(assistantPrompt, target) {
			t.Fatalf("prompt does not mention target %s", target)
		}
	}
}

func TestChatNotificationPreviewLikeWhatsApp(t *testing.T) {
	long := strings.Repeat("a", 200)
	cases := []struct {
		in   conversationMessageInput
		want string
	}{
		{conversationMessageInput{Body: "  Can you   see my chats  "}, "Can you see my chats"},
		{conversationMessageInput{MediaKeys: []string{"a"}}, "\U0001F4F7 Photo"},
		{conversationMessageInput{MediaKeys: []string{"a", "b"}}, "\U0001F4F7 Photos"},
		{conversationMessageInput{Location: &chatLocation{}}, "\U0001F4CD Location"},
		{conversationMessageInput{}, "Open your chat to read the message."},
	}
	for _, c := range cases {
		if got := chatNotificationPreview(c.in); got != c.want {
			t.Fatalf("preview %q, want %q", got, c.want)
		}
	}
	if got := []rune(chatNotificationPreview(conversationMessageInput{Body: long})); len(got) != 140 || got[139] != '…' {
		t.Fatalf("long text is clipped to 140 with an ellipsis, got %d", len(got))
	}
}
