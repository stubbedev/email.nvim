package mcpserver

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stubbedev/email.nvim/engine/internal/engine"
	"github.com/stubbedev/email.nvim/engine/internal/mailtest"
	"github.com/stubbedev/email.nvim/engine/internal/smtp"
	"github.com/stubbedev/email.nvim/engine/internal/smtp/smtptest"
)

func account(smtpPort int) engine.Config {
	a := engine.AccountConfig{
		Name: "Acct", Maildir: "acct", From: "Me <me@example.com>", Addresses: []string{"me@example.com"},
		Inbox: "INBOX", Sent: "Sent", Drafts: "Drafts", Archive: "Archive", Trash: "Trash",
	}
	if smtpPort != 0 {
		a.SMTP = &engine.SMTPConfig{Host: "127.0.0.1", Port: smtpPort, Security: smtp.None}
	}
	return engine.Config{Accounts: []engine.AccountConfig{a}, Alternatives: plainFirst}
}

func session(t *testing.T, cfg engine.Config) *mcp.ClientSession {
	t.Helper()
	mailtest.Setup(t, map[string]string{
		"INBOX/new/1": strings.Join([]string{
			"From: Alice <alice@example.com>", "To: me@example.com", "Subject: Invoice", "Message-ID: <inv@example.com>",
			`Content-Type: multipart/mixed; boundary="b"`, "",
			"--b", `Content-Type: multipart/alternative; boundary="a"`, "",
			"--a", "Content-Type: text/plain", "", "hello there",
			"--a", "Content-Type: text/html", "", "<p>hello <b>there</b></p>",
			"--a--",
			"--b", "Content-Type: application/pdf", `Content-Disposition: attachment; filename="../../escape.pdf"`, "Content-Transfer-Encoding: base64", "", "UERG",
			"--b--", "",
		}, "\n"),
		"INBOX/new/2": mailtest.Message("html@example.com", "Billing <b@example.com>", "me@example.com", "Due", "Thu, 19 Nov 2026 10:00:00 +0000", "x"),
	})
	t.Setenv("EMAIL_ENGINE_ATTACHMENT_DIR", t.TempDir())
	e, err := engine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	addTools(server, e, "/state/email-engine/config.json")
	serverSide, clientSide := mcp.NewInMemoryTransports()
	if _, err := server.Connect(t.Context(), serverSide, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "test"}, nil)
	cs, err := client.Connect(t.Context(), clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), result.IsError
}

func TestToolsReadTagAndExtract(t *testing.T) {
	cs := session(t, engine.Config{Alternatives: plainFirst})

	out, failed := call(t, cs, "notmuch_search", map[string]any{"query": "tag:inbox"})
	if failed || !strings.Contains(out, `"subject":"Invoice"`) || !strings.Contains(out, `"subject":"Due"`) {
		t.Errorf("search = %s", out)
	}

	out, failed = call(t, cs, "notmuch_show", map[string]any{"query": "id:inv@example.com"})
	var shown []Message
	if failed || json.Unmarshal([]byte(out), &shown) != nil || len(shown) != 1 {
		t.Fatalf("show = %s", out)
	}
	m := shown[0]
	if m.Subject != "Invoice" || strings.TrimSpace(m.Body) != "hello there" || len(m.Attachments) != 1 || m.Attachments[0].Part != 5 {
		t.Errorf("message = %+v", m)
	}
	out, _ = call(t, cs, "notmuch_show", map[string]any{"query": "id:inv@example.com", "include_html": true})
	if !strings.Contains(out, "rendered HTML") || !strings.Contains(out, "hello **there**") || strings.Contains(out, "<b>") {
		t.Errorf("show with html = %s", out)
	}

	out, failed = call(t, cs, "notmuch_extract", map[string]any{"message_id": "inv@example.com", "part": 5})
	if failed || !strings.HasPrefix(out, "wrote 3 bytes to ") {
		t.Fatalf("extract = %s", out)
	}
	path := strings.TrimPrefix(out, "wrote 3 bytes to ")
	if filepath.Base(path) != "escape.pdf" || !strings.HasPrefix(path, os.Getenv("EMAIL_ENGINE_ATTACHMENT_DIR")) {
		t.Errorf("extracted to %s", path)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "PDF" { //nolint:gosec
		t.Errorf("extracted %q %v", data, err)
	}

	if out, _ := call(t, cs, "notmuch_count", map[string]any{"query": "*", "output": "threads"}); out != "2" {
		t.Errorf("count = %s", out)
	}
	if out, failed := call(t, cs, "notmuch_tag", map[string]any{"query": "id:inv@example.com", "add": []string{"paid"}, "remove": []string{"inbox"}}); failed || !strings.HasPrefix(out, "tagged 1 messages") {
		t.Errorf("tag = %s", out)
	}
	if out, _ := call(t, cs, "notmuch_tags", map[string]any{"query": "id:inv@example.com"}); !strings.Contains(out, `"paid"`) || strings.Contains(out, `"inbox"`) {
		t.Errorf("tags = %s", out)
	}
}

func TestToolsRejectBadInput(t *testing.T) {
	cs := session(t, engine.Config{Alternatives: plainFirst})
	for name, args := range map[string]map[string]any{
		"notmuch_search":  {"query": " "},
		"notmuch_tag":     {"query": "*", "add": []string{"-flag"}},
		"notmuch_extract": {"message_id": "inv@example.com", "part": 0},
		"notmuch_count":   {"query": "*", "output": "bytes"},
	} {
		if out, failed := call(t, cs, name, args); !failed {
			t.Errorf("%s accepted %v: %s", name, args, out)
		}
	}
}

func TestDraftAndSend(t *testing.T) {
	fake := smtptest.Start(t, "PLAIN")
	cs := session(t, account(fake.Port))

	out, failed := call(t, cs, "email_draft", map[string]any{"reply_to": "inv@example.com", "body": "First go."})
	var first savedDraft
	if failed || json.Unmarshal([]byte(out), &first) != nil || first.DraftID == "" {
		t.Fatalf("draft = %s", out)
	}
	out, failed = call(t, cs, "email_draft", map[string]any{"reply_to": "inv@example.com", "body": "Paid, thanks.", "cc": "Bob <bob@example.org>", "draft_id": first.DraftID})
	var second savedDraft
	if failed || json.Unmarshal([]byte(out), &second) != nil || second.DraftID == first.DraftID {
		t.Fatalf("replacing draft = %s", out)
	}
	if out, _ := call(t, cs, "notmuch_count", map[string]any{"query": "tag:draft"}); out != "1" {
		t.Errorf("drafts after replacing = %s", out)
	}
	out, _ = call(t, cs, "notmuch_show", map[string]any{"query": "id:" + second.DraftID})
	var shown []Message
	if json.Unmarshal([]byte(out), &shown) != nil || len(shown) != 1 {
		t.Fatalf("show draft = %s", out)
	}
	if d := shown[0]; d.From != "Me <me@example.com>" || d.To != "Alice <alice@example.com>" || d.Cc != "Bob <bob@example.org>" || d.Subject != "Re: Invoice" || d.Body != "Paid, thanks." {
		t.Errorf("draft = %+v", d)
	}

	if out, failed := call(t, cs, "email_send", map[string]any{"draft_id": second.DraftID}); failed || !strings.HasPrefix(out, "sent draft ") {
		t.Fatalf("send = %s", out)
	}
	wire := fake.Messages()
	if len(wire) != 1 || !strings.Contains(wire[0], "In-Reply-To: <inv@example.com>") || !strings.Contains(wire[0], "References: <inv@example.com>") {
		t.Errorf("wire = %v", wire)
	}
	if !strings.Contains(fake.Log(), "RCPT TO:<alice@example.com>") || !strings.Contains(fake.Log(), "RCPT TO:<bob@example.org>") {
		t.Errorf("smtp session:\n%s", fake.Log())
	}
	for query, want := range map[string]string{"tag:draft": "0", "tag:sent and subject:Invoice": "1", "tag:replied and id:inv@example.com": "1"} {
		if out, _ := call(t, cs, "notmuch_count", map[string]any{"query": query}); out != want {
			t.Errorf("count %s = %s, want %s", query, out, want)
		}
	}

	attachment := filepath.Join(t.TempDir(), "receipt.txt")
	if err := os.WriteFile(attachment, []byte("receipt"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, failed = call(t, cs, "email_draft", map[string]any{"from": "me@example.com", "to": "carol@example.org", "subject": "Receipt", "body": "Attached.", "attachments": []string{attachment}})
	var fresh savedDraft
	if failed || json.Unmarshal([]byte(out), &fresh) != nil {
		t.Fatalf("new draft = %s", out)
	}
	if out, failed := call(t, cs, "email_send", map[string]any{"draft_id": fresh.DraftID}); failed {
		t.Fatalf("send new = %s", out)
	}
	if wire := fake.Messages(); len(wire) != 2 || !strings.Contains(wire[1], `filename=receipt.txt`) || !strings.Contains(wire[1], "cmVjZWlwdA==") {
		t.Errorf("wire with attachment = %v", wire)
	}

	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"email_send", map[string]any{"draft_id": "nope@example.com"}, "not found"},
		{"email_send", map[string]any{"draft_id": "inv@example.com"}, "not a draft"},
		{"email_draft", map[string]any{"to": "a@b.c", "from": "me@example.com", "body": "x", "draft_id": "inv@example.com"}, "not a draft"},
		{"email_draft", map[string]any{"to": "a@b.c", "from": "me@example.com", "body": "x", "draft_id": "nope@example.com"}, "not found"},
		{"email_draft", map[string]any{"to": "not an <address", "from": "me@example.com", "body": "x"}, "To header"},
		{"email_draft", map[string]any{"from": "me@example.com", "body": "x"}, "no recipients"},
		{"email_draft", map[string]any{"to": "a@b.c", "from": "stranger@example.net", "body": "x"}, "no configured account"},
		{"email_draft", map[string]any{"to": "a@b.c", "from": "me@example.com", "body": "x", "attachments": []string{"rel.txt"}}, "absolute path"},
		{"email_draft", map[string]any{"to": "a@b.c", "from": "me@example.com", "body": "x", "reply_all": true}, "reply_all needs reply_to"},
	} {
		if out, failed := call(t, cs, c.tool, c.args); !failed || !strings.Contains(out, c.want) {
			t.Errorf("%s %v = %s, want an error containing %q", c.tool, c.args, out, c.want)
		}
	}
	if len(fake.Messages()) != 2 {
		t.Errorf("a rejected call reached the server: %d messages", len(fake.Messages()))
	}
}

func TestSendNeedsSMTPAndDraftNeedsAccounts(t *testing.T) {
	cs := session(t, account(0))
	out, failed := call(t, cs, "email_draft", map[string]any{"reply_to": "inv@example.com", "body": "x"})
	var d savedDraft
	if failed || json.Unmarshal([]byte(out), &d) != nil {
		t.Fatalf("draft = %s", out)
	}
	if out, failed := call(t, cs, "email_send", map[string]any{"draft_id": d.DraftID}); !failed || !strings.Contains(out, "no smtp server configured") {
		t.Errorf("send without smtp = %s", out)
	}

	cs = session(t, engine.Config{Alternatives: plainFirst})
	if out, failed := call(t, cs, "email_draft", map[string]any{"reply_to": "inv@example.com", "body": "x"}); !failed || !strings.Contains(out, "no accounts are configured") || !strings.Contains(out, "/state/email-engine/config.json") {
		t.Errorf("draft without accounts = %s", out)
	}
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg, path, err := loadConfig("")
	if err != nil || len(cfg.Accounts) != 0 || !strings.HasSuffix(path, filepath.Join("email-engine", "config.json")) {
		t.Errorf("without a saved config = %+v %q %v", cfg, path, err)
	}
	if _, _, err := loadConfig(filepath.Join(t.TempDir(), "missing.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("explicit missing config = %v", err)
	}
	saved := account(25)
	saved.Alternatives = []string{"text/html"}
	if err := engine.SaveConfig(saved); err != nil {
		t.Fatal(err)
	}
	cfg, _, err = loadConfig("")
	if err != nil || len(cfg.Accounts) != 1 || cfg.Accounts[0].SMTP.Port != 25 || !slices.Equal(cfg.Alternatives, plainFirst) {
		t.Errorf("saved config = %+v %v", cfg, err)
	}
}

func TestSafeName(t *testing.T) {
	cases := map[string]string{
		"invoice.pdf":                "invoice.pdf",
		"../../.ssh/authorized_keys": "authorized_keys",
		`..\..\windows\system32`:     "system32",
		"":                           "part-3",
		"..":                         "part-3",
		".bashrc":                    "part-3.bashrc",
		"with\nnewline.txt":          "with_newline.txt",
	}
	for in, want := range cases {
		if got := safeName(in, 3); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncateKeepsRunesWhole(t *testing.T) {
	got := truncate("æøå", 3)
	if !strings.HasPrefix(got, "æ\n") {
		t.Errorf("truncate = %q", got)
	}
}
