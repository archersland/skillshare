package chatgptremote

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type fakeRPC struct {
	version, after, scope, savedID string
	duplicate, missing, failure    bool
	writes                         int
}

func (f *fakeRPC) call(method string, params any, result any) error {
	switch method {
	case "plugin/list":
		p, ok := params.(map[string]any)
		if !ok || fmt.Sprint(p["marketplaceKinds"]) != "[created-by-me-remote]" || p["forceRefetch"] != true {
			return errors.New("unexpected list parameters")
		}
		if f.missing {
			return json.Unmarshal([]byte(`{}`), result)
		}
		entry := fmt.Sprintf(`{"remotePluginId":"fixture-id","name":"fixture","version":%q,"source":{"type":"remote"},"shareContext":{"remotePluginId":"fixture-id","discoverability":%q,"sharePrincipals":[{"principalType":"user","principalId":"fixture-owner","role":"owner"}]}}`, f.version, f.scope)
		if f.duplicate {
			entry += "," + entry
		}
		return json.Unmarshal([]byte(`{"marketplaces":[{"plugins":[`+entry+`]}]}`), result)
	case "plugin/share/save":
		f.writes++
		p, ok := params.(map[string]string)
		if !ok || len(p) != 2 || p["remotePluginId"] != "fixture-id" || p["pluginPath"] == "" {
			return errors.New("unexpected save parameters")
		}
		if f.failure {
			return errors.New("simulated timeout")
		}
		f.version = f.after
		return json.Unmarshal([]byte(fmt.Sprintf(`{"remotePluginId":%q}`, f.savedID)), result)
	default:
		return errors.New("unexpected method")
	}
}

func TestUpdateExisting(t *testing.T) {
	for _, tt := range []struct {
		name      string
		change    func(*fakeRPC, *Update)
		writes    int
		wantErr   bool
		uncertain bool
	}{
		{"success", func(*fakeRPC, *Update) {}, 1, false, false},
		{"same version", func(f *fakeRPC, _ *Update) { f.version = "2" }, 0, false, false},
		{"unexpected version", func(f *fakeRPC, _ *Update) { f.version = "3" }, 0, true, false},
		{"wrong name", func(_ *fakeRPC, u *Update) { u.Name = "other" }, 0, true, false},
		{"missing ID", func(_ *fakeRPC, u *Update) { u.ID = "" }, 0, true, false},
		{"missing owner", func(_ *fakeRPC, u *Update) { u.OwnerFingerprint = "" }, 0, true, false},
		{"wrong owner", func(_ *fakeRPC, u *Update) { u.OwnerFingerprint = "another-owner" }, 0, true, false},
		{"duplicate", func(f *fakeRPC, _ *Update) { f.duplicate = true }, 0, true, false},
		{"incomplete catalog", func(f *fakeRPC, _ *Update) { f.missing = true }, 0, true, false},
		{"not private", func(f *fakeRPC, _ *Update) { f.scope = "UNLISTED" }, 0, true, false},
		{"unknown scope", func(f *fakeRPC, _ *Update) { f.scope = "" }, 0, true, false},
		{"save timeout", func(f *fakeRPC, _ *Update) { f.failure = true }, 1, true, true},
		{"wrong receipt", func(f *fakeRPC, _ *Update) { f.savedID = "other" }, 1, true, true},
		{"stale readback", func(f *fakeRPC, _ *Update) { f.after = "1" }, 1, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRPC{version: "1", after: "2", scope: "PRIVATE", savedID: "fixture-id"}
			plugins, err := inventory(f)
			if err != nil || len(plugins) != 1 {
				t.Fatalf("invalid test inventory: %v", err)
			}
			u := Update{ID: "fixture-id", Name: "fixture", Before: "1", After: "2", Path: t.TempDir(), OwnerFingerprint: plugins[0].OwnerFingerprint()}
			tt.change(f, &u)
			wrote, err := updateExisting(f, u)
			if (err != nil) != tt.wantErr || errors.Is(err, ErrUncertain) != tt.uncertain || f.writes != tt.writes || wrote != (tt.writes == 1 && !tt.wantErr) {
				t.Fatalf("wrote=%v writes=%d err=%v", wrote, f.writes, err)
			}
		})
	}
}

func TestSessionResponse(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		wantErr     bool
	}{
		{"notification then response", "{\"method\":\"notice\"}\n{\"id\":1,\"result\":{}}\n", false},
		{"server request", "{\"id\":1,\"method\":\"approve\"}\n", true},
		{"wrong id", "{\"id\":2,\"result\":{}}\n", true},
		{"rejected", "{\"id\":1,\"error\":{\"message\":\"SECRET\"}}\n", true},
		{"invalid", "not json\n", true},
		{"missing result", "{\"id\":1}\n", true},
		{"closed", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			s := &session{in: &output, out: bufio.NewScanner(strings.NewReader(tt.input))}
			var result map[string]any
			err := s.call("plugin/list", map[string]any{}, &result)
			if (err != nil) != tt.wantErr || (err != nil && strings.Contains(err.Error(), "SECRET")) {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Count(output.String(), "\n") != 1 {
				t.Fatal("unexpected extra request")
			}
		})
	}
}
