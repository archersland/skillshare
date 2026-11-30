// Package chatgptremote implements the experimental Codex app-server protocol
// for updating existing private ChatGPT plugins. It does not expose a CLI target.
package chatgptremote

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ErrUncertain means a write may have reached the server. Reconcile by reading
// the remote inventory before considering another write; do not retry blindly.
var ErrUncertain = errors.New("remote update outcome uncertain; reconcile inventory before retrying")

type principal struct {
	ID   string `json:"principalId"`
	Type string `json:"principalType"`
	Role string `json:"role"`
}

type shareContext struct {
	ID              string       `json:"remotePluginId"`
	Version         string       `json:"remoteVersion"`
	Discoverability string       `json:"discoverability"`
	Principals      *[]principal `json:"sharePrincipals"`
}

// Plugin describes the remote release, not its local installation state.
type Plugin struct {
	ID      string `json:"remotePluginId"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Source  struct {
		Type string `json:"type"`
	} `json:"source"`
	Share *shareContext `json:"shareContext"`
}

func (p Plugin) privateOwnerOnly() bool {
	if p.Source.Type != "remote" || p.Share == nil || p.Share.ID != p.ID || p.Share.Discoverability != "PRIVATE" || p.Share.Principals == nil {
		return false
	}
	principals := *p.Share.Principals
	return len(principals) == 1 && principals[0].Type == "user" && principals[0].Role == "owner" && (p.Share.Version == "" || p.Share.Version == p.Version)
}

// OwnerFingerprint identifies the sole private owner without exposing their ID.
// Missing ownership evidence is not sufficient for a reviewed native update.
func (p Plugin) OwnerFingerprint() string {
	if !p.privateOwnerOnly() || (*p.Share.Principals)[0].ID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte((*p.Share.Principals)[0].ID))
	return hex.EncodeToString(sum[:])
}

type caller interface {
	call(method string, params any, result any) error
}

func inventory(r caller) ([]Plugin, error) {
	var response struct {
		Marketplaces *[]struct {
			Plugins *[]Plugin `json:"plugins"`
		} `json:"marketplaces"`
		LoadErrors []json.RawMessage `json:"marketplaceLoadErrors"`
	}
	if err := r.call("plugin/list", map[string]any{"marketplaceKinds": []string{"created-by-me-remote"}, "forceRefetch": true}, &response); err != nil {
		return nil, err
	}
	if response.Marketplaces == nil || len(response.LoadErrors) != 0 {
		return nil, errors.New("remote catalog incomplete")
	}
	plugins := []Plugin{}
	for _, m := range *response.Marketplaces {
		if m.Plugins == nil {
			return nil, errors.New("remote catalog missing plugin list")
		}
		for _, p := range *m.Plugins {
			if p.ID != "" && p.Name != "" && p.Source.Type == "remote" {
				plugins = append(plugins, p)
			}
		}
	}
	return plugins, nil
}

// Update is a binding to one reviewed release and one existing remote ID.
// Path must point to the immutable, validated bundle supplied by the caller.
// The caller owns bundle validation, version assignment and explicit consent.
type Update struct {
	ID, Name, Before, After, Path string

	OwnerFingerprint string
}

func selectPlugin(r caller, u Update) (Plugin, error) {
	plugins, err := inventory(r)
	if err != nil {
		return Plugin{}, err
	}
	var found Plugin
	matches := 0
	for _, p := range plugins {
		if p.ID == u.ID {
			found = p
			matches++
		}
	}
	if matches != 1 || found.Name != u.Name || !found.privateOwnerOnly() || found.Version == "" || (u.OwnerFingerprint != "" && found.OwnerFingerprint() != u.OwnerFingerprint) {
		return Plugin{}, errors.New("remote identity, version or private owner-only scope not verified")
	}
	return found, nil
}

// updateExisting returns wrote=false when the target version is already listed.
// A matching version is not proof of byte-for-byte content equality.
func updateExisting(r caller, u Update) (wrote bool, err error) {
	if strings.TrimSpace(u.ID) == "" || strings.TrimSpace(u.Name) == "" || strings.TrimSpace(u.Before) == "" || strings.TrimSpace(u.After) == "" || u.Before == u.After || !filepath.IsAbs(u.Path) {
		return false, errors.New("invalid remote update binding")
	}
	p, err := selectPlugin(r, u)
	if err != nil {
		return false, err
	}
	if p.Version == u.After {
		return false, nil
	}
	if p.Version != u.Before {
		return false, errors.New("remote version changed since review")
	}
	var saved struct {
		ID string `json:"remotePluginId"`
	}
	// An existing ID is mandatory. Never send discoverability or shareTargets:
	// app-server treats these as creation-only settings.
	if err := r.call("plugin/share/save", map[string]string{"pluginPath": u.Path, "remotePluginId": u.ID}, &saved); err != nil || saved.ID != u.ID {
		return false, ErrUncertain
	}
	p, err = selectPlugin(r, u)
	if err != nil || p.Version != u.After {
		return false, ErrUncertain
	}
	return true, nil
}

// session is a single-use serial JSON-RPC connection. The operation context
// bounds both reads and writes; cancellation kills the child and closes its pipes.
type session struct {
	in  io.Writer
	out *bufio.Scanner
	id  int
}

func (s *session) send(message any) error {
	return json.NewEncoder(s.in).Encode(message)
}

func (s *session) call(method string, params any, result any) error {
	s.id++
	if err := s.send(map[string]any{"id": s.id, "method": method, "params": params}); err != nil {
		return fmt.Errorf("%s: write failed", method)
	}
	for s.out.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(s.out.Bytes(), &msg) != nil {
			return fmt.Errorf("%s: malformed app-server message", method)
		}
		if len(msg.ID) == 0 && msg.Method != "" {
			continue // notifications only; never approve server requests
		}
		var id int
		if msg.Method != "" || json.Unmarshal(msg.ID, &id) != nil || id != s.id || (len(msg.Error) != 0 && string(msg.Error) != "null") || len(msg.Result) == 0 || string(msg.Result) == "null" {
			return fmt.Errorf("%s: unexpected or rejected app-server response", method)
		}
		if json.Unmarshal(msg.Result, result) != nil {
			return fmt.Errorf("%s: invalid app-server result", method)
		}
		return nil
	}
	return fmt.Errorf("%s: app-server closed or timed out", method)
}

func withSession(ctx context.Context, executable string, env []string, run func(caller) error) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "app-server")
	cmd.Env = env // nil inherits the native client environment; no credential extraction
	cmd.Stderr = io.Discard
	in, err := cmd.StdinPipe()
	if err != nil {
		return errors.New("cannot open app-server input")
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return errors.New("cannot open app-server output")
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return errors.New("cannot start Codex app-server")
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	// Close the parent pipes on cancellation even if a descendant inherited them.
	stop := context.AfterFunc(ctx, func() { _ = in.Close(); _ = out.Close() })
	defer stop()
	s := &session{in: in, out: bufio.NewScanner(out)}
	s.out.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var initialized map[string]any
	if err := s.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "skillshare", "version": "0.1.0"}, "capabilities": map[string]bool{"experimentalApi": true}}, &initialized); err != nil {
		return err
	}
	if err := s.send(map[string]string{"method": "initialized"}); err != nil {
		return errors.New("app-server initialization failed")
	}
	return run(s)
}

// Inventory reads only the user's created remote catalog. It never starts a thread.
func Inventory(ctx context.Context, executable string, env []string) (plugins []Plugin, err error) {
	err = withSession(ctx, executable, env, func(r caller) error {
		var e error
		plugins, e = inventory(r)
		return e
	})
	return
}

// UpdateExisting updates an existing private plugin once and reads it back.
// It must only be called after a caller validates a reviewed immutable bundle.
func UpdateExisting(ctx context.Context, executable string, env []string, u Update) (wrote bool, err error) {
	err = withSession(ctx, executable, env, func(r caller) error {
		var e error
		wrote, e = updateExisting(r, u)
		return e
	})
	return
}
