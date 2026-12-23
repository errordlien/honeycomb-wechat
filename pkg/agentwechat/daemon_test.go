package agentwechat

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// TestRealProgram checks what can be checked of the real agent-wechat without
// a WeChat account: starting, restarting, its rules for requests, stopping.
func TestRealProgram(t *testing.T) {
	binary := os.Getenv("WX_BINARY")
	if binary == "" {
		t.Skip("WX_BINARY isn't set")
	}
	dir := t.TempDir()
	cfg := Config{Binary: binary, DataDir: dir, Listen: "127.0.0.1:16174", ComputerName: "Honeycomb"}
	log := zerolog.New(zerolog.NewTestWriter(t))
	b, err := Start(t.Context(), log, cfg)
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			b.Stop()
		}
	}()

	var account accountInfo
	if err = b.api.post(t.Context(), path("accounts"), "", struct{}{}, &account); err != nil {
		t.Fatal(err)
	}
	c := newClient(b, "wxid_me")
	c.setAccount(account.ID)
	if cursor, err := b.api.newestCursor(t.Context(), account.ID); err != nil || cursor == "" {
		t.Errorf("newest cursor is %q: %v", cursor, err)
	}
	// The body is checked before the login is, so a wrong one says
	// invalid_request instead.
	source := map[string]string{"kind": "prepared", "preparationId": "x"}
	upload, err := c.upload(t.Context(), &outgoingPNG)
	if err != nil {
		t.Fatal(err)
	}
	quote := map[string]string{"serverId": "123"}
	for name, body := range map[string]map[string]any{
		"text":     {"kind": "text", "threadId": "a", "text": "hi", "quote": quote},
		"mentions": {"kind": "text", "threadId": "1@chatroom", "text": "hi", "mentions": map[string]any{"userIds": []string{"wxid_a"}}},
		"image":    {"kind": "image", "threadId": "a", "sourceId": upload, "imageQuality": "original", "quote": quote},
		"video":    {"kind": "video", "threadId": "a", "sourceId": upload, "videoQuality": "normal", "quote": quote},
		"voice":    {"kind": "voice", "threadId": "a", "sourceId": upload, "quote": quote},
		"file":     {"kind": "file", "threadId": "a", "sourceId": upload},
		"sticker":  {"kind": "sticker", "threadId": "a", "source": source, "quote": quote},
	} {
		if _, err = c.send(t.Context(), body, "sends", time.Second); !hasCode(err, "auth_required") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err = c.Typing(t.Context(), "wxid_a", true); !hasCode(err, "auth_required") {
		t.Errorf("typing: %v", err)
	}
	if _, err = c.prepareSticker(t.Context(), upload); err != nil {
		t.Errorf("sticker: %v", err)
	}

	// Dying must bring it back, with the login still there.
	var status struct {
		PID int `json:"pid"`
	}
	if err = b.api.get(t.Context(), "/v1/status", nil, &status); err != nil || status.PID == 0 {
		t.Fatalf("its process is %d: %v", status.PID, err)
	} else if err = syscall.Kill(status.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	time.Sleep(500 * time.Millisecond)
	for {
		accounts, err := b.accounts(ctx)
		if err == nil {
			if len(accounts) != 1 {
				t.Fatalf("%d accounts after a restart", len(accounts))
			}
			break
		} else if wait(ctx, pollInterval) != nil {
			t.Fatalf("it never came back: %v", err)
		}
	}

	b.remove(t.Context(), account.ID)
	if _, err = os.Stat(filepath.Join(dir, "accounts", account.ID)); !os.IsNotExist(err) {
		t.Errorf("the login's files are still there: %v", err)
	}
	stopped = true
	started := time.Now()
	b.Stop()
	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("stopping took %s", took)
	}
	if err = b.api.get(t.Context(), "/health", nil, nil); err == nil {
		t.Error("it's still running")
	}
}
