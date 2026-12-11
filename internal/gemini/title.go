package gemini

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/transport"
)

// RenameConversation sets the title of an existing Gemini conversation with the
// MUAZcd (UPDATE_CONVERSATION) batchexecute RPC.
func (ac *AccountClient) RenameConversation(ctx context.Context, cid, title string) error {
	cid = strings.TrimSpace(cid)
	title = strings.TrimSpace(title)
	if cid == "" || title == "" {
		return nil
	}
	if len([]rune(title)) > maxConversationTitle {
		title = string([]rune(title)[:maxConversationTitle])
	}

	sess, err := ac.acquireSession(ctx)
	if err != nil {
		return err
	}
	ac.mu.RLock()
	at := ac.at
	bl := ac.bl
	fSid := ac.fSid
	cookie := ac.cookieHeader
	lang := ac.locale
	authUser := ac.authUser
	ac.mu.RUnlock()
	if lang == "" {
		lang = "en"
	}

	payloadBytes, _ := json.Marshal([]any{nil, [][]string{{"title"}}, []any{cid, title}})
	freqBytes, _ := json.Marshal([][][]any{{{"MUAZcd", string(payloadBytes), nil, "generic"}}})

	q := url.Values{}
	q.Set("rpcids", "MUAZcd")
	sourcePath := "/app"
	if authUser > 0 {
		sourcePath = "/u/" + strconv.Itoa(authUser) + "/app"
	}
	q.Set("source-path", sourcePath)
	if authUser > 0 {
		q.Set("authuser", strconv.Itoa(authUser))
	}
	if bl != "" {
		q.Set("bl", bl)
	}
	if fSid != "" {
		q.Set("f.sid", fSid)
	}
	q.Set("hl", lang)
	q.Set("_reqid", strconv.FormatInt(ac.nextReqID(), 10))
	q.Set("rt", "c")

	form := url.Values{}
	form.Set("at", at)
	form.Set("f.req", string(freqBytes))
	_, err = sess.Client.Do(ctx, transport.RequestOptions{
		Method: "POST",
		URL:    Origin + "/_/BardChatUi/data/batchexecute?" + q.Encode(),
		Kind:   transport.ReqKindCORS,
		Headers: map[string]string{
			"content-type":  "application/x-www-form-urlencoded;charset=utf-8",
			"x-same-domain": "1",
			"cookie":        cookie,
		},
		Body:    []byte(form.Encode()),
		Timeout: 15 * time.Second,
	})
	return err
}

// RenameConversationAsync fires the rename after a short delay so our title
// overwrites the web app's async auto-titler without blocking the response.
func (ac *AccountClient) RenameConversationAsync(cid, title string) {
	if strings.TrimSpace(cid) == "" || strings.TrimSpace(title) == "" {
		return
	}
	go func() {
		time.Sleep(renameAfter)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = ac.RenameConversation(ctx, cid, title)
	}()
}

const renameAfter = 8 * time.Second
const maxConversationTitle = 120

// DeriveConversationTitle builds a short readable title from the user's first turn.
func DeriveConversationTitle(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[:i]
	}
	fields := strings.Fields(s)
	for len(fields) > 0 {
		f := fields[0]
		if strings.HasPrefix(f, "@") || strings.HasPrefix(f, "#") || strings.HasPrefix(f, ">") {
			fields = fields[1:]
			continue
		}
		break
	}
	s = strings.Join(fields, " ")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.Trim(s, " \t\n\r`*_~\"'")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}

	const limit = 60
	r := []rune(s)
	if len(r) <= limit {
		return strings.TrimRight(s, " .,;:-?!")
	}
	cut := string(r[:limit])
	if i := strings.LastIndexAny(cut, " "); i > limit/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(strings.TrimSpace(cut), " .,;:-?!")
}
