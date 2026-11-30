package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"skillshare/internal/plugin/chatgptremote"
)

func chatGPTFixture(t *testing.T) (*Service, Request, *string, *int) {
	t.Helper()
	t.Setenv(chatGPTOptIn, "1")
	home := t.TempDir()
	root := filepath.Join(home, "bundle")
	for path, content := range map[string]string{
		"plugin.json":               `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"fixture","version":"0.1.1","extensions":{"com.openai":{"interface":{"capabilities":["Skills"]}}}}`,
		".codex-plugin/plugin.json": `{"name":"fixture","version":"0.1.1","skills":"./skills/"}`,
		"skills/fixture/SKILL.md":    "---\nname: fixture\ndescription: Fixture\n---\nExample.",
	} {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	version, writes := "0.1.0", 0
	s := &Service{ConfigPath: filepath.Join(home, "config.yaml"), StateDir: filepath.Join(home, "state")}
	s.findCodex = func() (string, []string) { return "fixture-codex", nil }
	s.chatGPTInventory = func(_ context.Context, _ string, _ []string) ([]chatgptremote.Plugin, error) {
		var plugins []chatgptremote.Plugin
		err := json.Unmarshal([]byte(`[{"remotePluginId":"fixture-id","name":"fixture","version":"`+version+`","source":{"type":"remote"},"shareContext":{"remotePluginId":"fixture-id","discoverability":"PRIVATE","sharePrincipals":[{"principalType":"user","principalId":"fixture-owner","role":"owner"}]}}]`), &plugins)
		return plugins, err
	}
	s.chatGPTUpdate = func(_ context.Context, bin string, _ []string, u chatgptremote.Update) (bool, error) {
		if bin != "fixture-codex" || u.ID != "fixture-id" || u.OwnerFingerprint == "" || u.Path == root {
			t.Fatal("unreviewed remote update")
		}
		if _, _, _, err := reviewChatGPTBundle(u.Path); err != nil {
			t.Fatal(err)
		}
		writes++
		version = u.After
		return true, nil
	}
	r := Request{Action: "update", Name: "fixture", Targets: []string{"chatgpt"}, ChatGPTUpdate: &ChatGPTUpdateRequest{
		RemoteID: "fixture-id", ExpectedVersion: "0.1.0", BundlePath: root,
	}}
	return s, r, &version, &writes
}

func TestChatGPTTargetPreviewApply(t *testing.T) {
	s, r, version, writes := chatGPTFixture(t)
	ctx := context.Background()
	if !slices.Contains(Targets, "chatgpt") {
		t.Fatal("native target not registered")
	}
	h := s.host(ctx, "chatgpt")
	if h.Status != HostReady || len(h.RemoteCatalog) != 1 || len(h.Installed) != 0 {
		t.Fatalf("unexpected inventory: %+v", h)
	}
	p, err := s.Preview(ctx, r)
	if err != nil || p.Revision == "" || *writes != 0 {
		t.Fatalf("preview: %v, writes=%d", err, *writes)
	}
	got, err := s.Apply(ctx, r, p.Revision)
	if err != nil || got.Results[0].Status != "updated" || *writes != 1 || *version != "0.1.1" {
		t.Fatalf("apply: %+v, %v, writes=%d", got, err, *writes)
	}
	p, err = s.Preview(ctx, r)
	if err != nil || p.Changes[0].Action != "noop" {
		t.Fatalf("idempotent preview: %+v, %v", p, err)
	}
	if _, err = s.Apply(ctx, r, p.Revision); err != nil || *writes != 1 {
		t.Fatalf("idempotent apply: %v, writes=%d", err, *writes)
	}
	if _, err = os.Stat(s.ConfigPath); !os.IsNotExist(err) {
		t.Fatal("remote operation wrote shared configuration")
	}
}

func TestChatGPTTargetRejectsStaleAndUnsafeRequests(t *testing.T) {
	s, r, _, writes := chatGPTFixture(t)
	ctx := context.Background()
	p, err := s.Preview(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.ChatGPTUpdate.BundlePath, "skills", "fixture", "SKILL.md"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, r, p.Revision); err == nil || *writes != 0 {
		t.Fatal("stale revision was accepted")
	}
	if _, err := s.Preview(ctx, Request{Action: "sync", Targets: []string{"chatgpt"}}); err == nil {
		t.Fatal("automatic remote sync was accepted")
	}
	if err := os.WriteFile(filepath.Join(r.ChatGPTUpdate.BundlePath, "extra.txt"), []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Preview(ctx, r); err == nil {
		t.Fatal("unsupported bundle file was accepted")
	}
	t.Setenv(chatGPTOptIn, "")
	if h := s.host(ctx, "chatgpt"); h.Status != HostBlocked {
		t.Fatal("target enabled without consent")
	}
	if _, err := s.Preview(ctx, r); err == nil {
		t.Fatal("remote update allowed without consent")
	}
}

func TestChatGPTTargetUncertainDoesNotRetry(t *testing.T) {
	s, r, _, writes := chatGPTFixture(t)
	ctx := context.Background()
	s.chatGPTUpdate = func(context.Context, string, []string, chatgptremote.Update) (bool, error) {
		*writes++
		return false, chatgptremote.ErrUncertain
	}
	p, err := s.Preview(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Apply(ctx, r, p.Revision); !errors.Is(err, chatgptremote.ErrUncertain) {
		t.Fatalf("expected uncertain result, got %v", err)
	}
	if _, err = s.Preview(ctx, r); err == nil || *writes != 1 {
		t.Fatal("unresolved write can be retried")
	}
	marker := filepath.Join(s.StateDir, "chatgpt-remote", hash([]byte(r.ChatGPTUpdate.RemoteID))+".pending")
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var receipt map[string]string
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt["remoteId"] != r.ChatGPTUpdate.RemoteID || receipt["after"] != "0.1.1" {
		t.Fatalf("invalid reconciliation receipt: %v", err)
	}
}
