package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"skillshare/internal/plugin/chatgptremote"
	"skillshare/internal/utils"
)

const chatGPTOptIn = "SKILLSHARE_EXPERIMENTAL_CHATGPT"

// ChatGPTUpdateRequest is deliberately separate from persistent package recipes.
// Its local bundle is reviewed and staged before an explicitly selected remote
// release is updated. No automatic sync, installation or account sharing.
type ChatGPTUpdateRequest struct {
	RemoteID        string `json:"remoteId"`
	ExpectedVersion string `json:"expectedVersion"`
	BundlePath      string `json:"bundlePath"`
}

type ChatGPTRelease struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Version          string `json:"version"`
	PrivateOwnerOnly bool   `json:"privateOwnerOnly"`
}

type chatGPTPlan struct {
	update chatgptremote.Update

	executable string
	digest     string
	marker     string
}

func (s *Service) chatGPTGate() error {
	if s.ProjectRoot != "" {
		return errors.New("ChatGPT remote releases are user-scoped; use global mode")
	}
	if _, exists := s.account("chatgpt"); exists {
		return errors.New("ChatGPT target name is already used by a configured account")
	}
	if os.Getenv(chatGPTOptIn) != "1" {
		return fmt.Errorf("experimental ChatGPT remote target is disabled; set %s=1 explicitly", chatGPTOptIn)
	}
	return nil
}

func (s *Service) chatGPTCLI() string {
	find := s.findCodex
	if find == nil {
		find = newCodexFinder().find
	}
	bin, _ := find()
	return bin
}

func (s *Service) readChatGPT(ctx context.Context, bin string) ([]chatgptremote.Plugin, error) {
	read := s.chatGPTInventory
	if read == nil {
		read = chatgptremote.Inventory
	}
	return read(ctx, bin, nil)
}

func (s *Service) chatGPTHost(ctx context.Context) Host {
	h := Host{Target: "chatgpt", Status: HostReady, Installed: []Installed{}}
	if err := s.chatGPTGate(); err != nil {
		h.fail(err)
		return h
	}
	plugins, err := s.readChatGPT(ctx, s.chatGPTCLI())
	if err != nil {
		h.fail(err)
		return h
	}
	for _, p := range plugins {
		h.RemoteCatalog = append(h.RemoteCatalog, ChatGPTRelease{
			ID: p.ID, Name: p.Name, Version: p.Version,
			PrivateOwnerOnly: p.OwnerFingerprint() != "",
		})
	}
	return h
}

// A minimal skills-only native bundle is intentionally narrower than generic
// plugin sources. Never silently drop hooks, apps, MCP servers, or assets.
func reviewChatGPTBundle(root string) (name, version, digest string, err error) {
	if !filepath.IsAbs(root) {
		return "", "", "", errors.New("choose an absolute path to a dedicated local plugin bundle")
	}
	count, skills := 0, 0
	var size int64
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if utils.IsLinkMode(path, info.Mode()) {
			return errors.New("ChatGPT bundle may not contain symlinks")
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			if !d.IsDir() {
				return errors.New("ChatGPT bundle must be a directory")
			}
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		count++
		if count > 300 {
			return errors.New("ChatGPT bundle has too many entries")
		}
		if d.IsDir() {
			if len(parts) == 1 && (parts[0] == "skills" || parts[0] == ".codex-plugin") ||
				len(parts) == 2 && parts[0] == "skills" && namePattern.MatchString(parts[1]) {
				return nil
			}
			return errors.New("ChatGPT bundle contains an unsupported directory")
		}
		if !info.Mode().IsRegular() {
			return errors.New("ChatGPT bundle contains a non-regular file")
		}
		size += info.Size()
		if size > 8*1024*1024 || info.Size() > 2*1024*1024 {
			return errors.New("ChatGPT bundle exceeds the experimental size limit")
		}
		switch filepath.ToSlash(rel) {
		case "plugin.json", ".codex-plugin/plugin.json":
			return nil
		}
		if len(parts) == 3 && parts[0] == "skills" && namePattern.MatchString(parts[1]) && parts[2] == "SKILL.md" {
			skills++
			return nil
		}
		return errors.New("ChatGPT bundle contains unsupported files; only native manifests and SKILL.md files are supported")
	})
	if err != nil {
		return "", "", "", err
	}
	if skills == 0 {
		return "", "", "", errors.New("ChatGPT bundle must contain at least one skill")
	}
	name, version, err = chatGPTManifest(filepath.Join(root, "plugin.json"), true)
	if err != nil {
		return "", "", "", err
	}
	codexName, codexVersion, err := chatGPTManifest(filepath.Join(root, ".codex-plugin", "plugin.json"), false)
	if err != nil {
		return "", "", "", err
	}
	if name != codexName || version != codexVersion {
		return "", "", "", errors.New("native manifests disagree on name or version")
	}
	digest, err = treeDigest(root)
	return
}

// Parse object keys explicitly so duplicate fields cannot be interpreted
// differently by Skillshare and the remote manifest parser.
func chatGPTObject(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	first, err := dec.Token()
	if err != nil || first != json.Delim('{') {
		return nil, errors.New("expected a native manifest object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || !slices.Contains(allowed, key) || fields[key] != nil {
			return nil, errors.New("unsupported or duplicate native manifest field")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errors.New("invalid native manifest value")
		}
		fields[key] = value
	}
	last, err := dec.Token()
	if err != nil || last != json.Delim('}') || !json.Valid(raw) {
		return nil, errors.New("invalid native manifest")
	}
	return fields, nil
}

func chatGPTInterface(raw json.RawMessage) error {
	if raw == nil {
		return nil
	}
	fields, err := chatGPTObject(raw, "displayName", "shortDescription", "longDescription", "developerName", "category", "defaultPrompt", "capabilities")
	if err != nil {
		return err
	}
	if caps := fields["capabilities"]; caps != nil {
		var values []string
		if json.Unmarshal(caps, &values) != nil || !slices.Equal(values, []string{"Skills"}) {
			return errors.New("only the Skills capability is supported")
		}
	}
	return nil
}

func chatGPTManifest(path string, root bool) (name, version string, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", errors.New("both native ChatGPT and Codex manifests are required")
	}
	fields, err := chatGPTObject(raw, "$schema", "name", "version", "description", "author", "skills", "interface", "extensions")
	if err != nil {
		return "", "", err
	}
	if json.Unmarshal(fields["name"], &name) != nil || !namePattern.MatchString(name) ||
		json.Unmarshal(fields["version"], &version) != nil {
		return "", "", errors.New("invalid manifest name or version")
	}
	if _, ok := chatGPTVersion(version); !ok {
		return "", "", errors.New("experimental releases require a numeric major.minor.patch version")
	}
	if root {
		var schema string
		if json.Unmarshal(fields["$schema"], &schema) != nil || schema != "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json" {
			return "", "", errors.New("unsupported root plugin schema")
		}
	} else if fields["$schema"] != nil || fields["extensions"] != nil {
		return "", "", errors.New("unsupported Codex manifest fields")
	}
	if field := fields["skills"]; field != nil {
		var skills string
		if json.Unmarshal(field, &skills) != nil || !slices.Contains([]string{"skills", "./skills", "./skills/"}, skills) {
			return "", "", errors.New("skills must use the reviewed skills directory")
		}
	}
	if err := chatGPTInterface(fields["interface"]); err != nil {
		return "", "", err
	}
	if extension := fields["extensions"]; extension != nil {
		extensions, err := chatGPTObject(extension, "com.openai")
		if err != nil {
			return "", "", err
		}
		if openAI := extensions["com.openai"]; openAI != nil {
			openAIFields, err := chatGPTObject(openAI, "interface")
			if err != nil {
				return "", "", err
			}
			if err := chatGPTInterface(openAIFields["interface"]); err != nil {
				return "", "", err
			}
		}
	}
	return name, version, nil
}

func chatGPTVersion(version string) ([]uint64, bool) {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return nil, false
	}
	numbers := make([]uint64, len(parts))
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil || strconv.FormatUint(n, 10) != part {
			return nil, false
		}
		numbers[i] = n
	}
	return numbers, true
}

func (s *Service) previewChatGPT(ctx context.Context, r Request) (*Plan, error) {
	if err := s.chatGPTGate(); err != nil {
		return nil, err
	}
	u := r.ChatGPTUpdate
	if u == nil || r.Action != "update" || !slices.Equal(r.Targets, []string{"chatgpt"}) ||
		!namePattern.MatchString(r.Name) || r.Source != "" || r.SourceRef != "" || r.Entry != "" ||
		r.Plugin != "" || r.From != "" || r.All || r.HerdrPanel || len(r.Plugins) != 0 || len(r.Names) != 0 ||
		u.RemoteID == "" || strings.TrimSpace(u.RemoteID) != u.RemoteID || strings.ContainsAny(u.RemoteID, "\x00\r\n") ||
		!filepath.IsAbs(u.BundlePath) || !filepath.IsAbs(s.StateDir) || !filepath.IsAbs(s.ConfigPath) {
		return nil, errors.New("select one ChatGPT remote ID, expected version, name and absolute local bundle in global mode")
	}
	before, ok := chatGPTVersion(u.ExpectedVersion)
	if !ok {
		return nil, errors.New("expected version must be numeric major.minor.patch")
	}
	root, err := filepath.EvalSymlinks(u.BundlePath)
	if err != nil {
		return nil, errors.New("cannot resolve the reviewed local bundle")
	}
	name, version, digest, err := reviewChatGPTBundle(root)
	if err != nil {
		return nil, err
	}
	after, _ := chatGPTVersion(version)
	if name != r.Name || slices.Compare(after, before) <= 0 {
		return nil, errors.New("bundle name must match the selected plugin and its version must advance")
	}
	marker := filepath.Join(s.StateDir, "chatgpt-remote", hash([]byte(u.RemoteID))+".pending")
	if err := noSymlink(s.StateDir, marker); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		return nil, fmt.Errorf("unresolved remote update receipt at %s; inspect the remote release before clearing it manually", marker)
	}
	bin := s.chatGPTCLI()
	plugins, err := s.readChatGPT(ctx, bin)
	if err != nil {
		return nil, err
	}
	var selected chatgptremote.Plugin
	matches := 0
	for _, p := range plugins {
		if p.ID == u.RemoteID {
			selected = p
			matches++
		}
	}
	owner := selected.OwnerFingerprint()
	if matches != 1 || selected.Name != name || owner == "" {
		return nil, errors.New("remote ID, name and private sole-owner scope could not be verified")
	}
	if selected.Version != u.ExpectedVersion && selected.Version != version {
		return nil, errors.New("remote version differs from the reviewed transition")
	}
	action := "update"
	message := fmt.Sprintf("Update existing private remote release from %s to %s; publishing is not installation.", u.ExpectedVersion, version)
	if selected.Version == version {
		action = "noop"
		message = "Target version is already advertised; no write. Content equivalence has not been verified."
	}
	plan := &Plan{Changes: []Change{{
		Name: name, Target: "chatgpt", ID: u.RemoteID, Action: action, Message: message,
		Binding: Binding{ID: u.RemoteID, Source: root, Plugin: name, Version: version, Digest: digest, Components: []string{"skills"}},
		Components: []string{"skills"},
	}}}
	plan.chatGPT = &chatGPTPlan{
		update: chatgptremote.Update{
			ID: u.RemoteID, Name: name, Before: u.ExpectedVersion, After: version, Path: root,
			OwnerFingerprint: owner,
		},
		executable: bin, digest: digest, marker: marker,
	}
	fingerprint, err := json.Marshal(map[string]any{
		"request": r, "config": s.ConfigPath, "state": s.StateDir, "codexHome": os.Getenv("CODEX_HOME"),
		"executable": bin, "root": root, "digest": digest, "owner": owner, "remoteVersion": selected.Version,
	})
	if err != nil {
		return nil, err
	}
	plan.Revision = hash(fingerprint)
	return plan, nil
}

// Called only after Service.Apply takes the native operation lock and reruns
// Preview with the same revision. This does not create a portable declaration
// or mark a remote publication as a local install.
func (s *Service) applyChatGPT(ctx context.Context, plan *Plan) (*Result, error) {
	p := plan.chatGPT
	outcome := Outcome{Name: p.update.Name, Target: "chatgpt", Status: "unchanged", Message: plan.Changes[0].Message}
	result := &Result{Results: []Outcome{outcome}}
	if plan.Changes[0].Action == "noop" {
		return result, nil
	}
	if err := s.chatGPTGate(); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp("", "skillshare-chatgpt-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	staged, err := filepath.EvalSymlinks(stage)
	if err != nil {
		return nil, err
	}
	if err := copyTree(p.update.Path, staged); err != nil {
		return nil, err
	}
	name, version, digest, err := reviewChatGPTBundle(staged)
	if err != nil || name != p.update.Name || version != p.update.After || digest != p.digest {
		return nil, errors.New("bundle changed during staging; preview again")
	}
	if err := noSymlink(s.StateDir, p.marker); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p.marker), 0700); err != nil {
		return nil, err
	}
	if err := noSymlink(s.StateDir, p.marker); err != nil {
		return nil, err
	}
	receipt, err := os.OpenFile(p.marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, errors.New("remote update is already pending or its receipt cannot be created")
	}
	// Keep enough local evidence to reconcile an interrupted write. The account
	// principal ID and share URL are never stored; this receipt is not synced.
	receiptErr := json.NewEncoder(receipt).Encode(map[string]string{
		"remoteId": p.update.ID, "name": p.update.Name, "before": p.update.Before,
		"after": p.update.After, "digest": p.digest, "ownerFingerprint": p.update.OwnerFingerprint,
	})
	if receiptErr == nil {
		receiptErr = receipt.Sync()
	}
	if err := errors.Join(receiptErr, receipt.Close()); err != nil {
		return nil, err
	}
	update := p.update
	update.Path = staged
	write := s.chatGPTUpdate
	if write == nil {
		write = chatgptremote.UpdateExisting
	}
	wrote, err := write(ctx, p.executable, nil, update)
	// Leave the receipt in place on uncertain outcomes or process interruption.
	// Never infer success or automatically resend a potentially completed write.
	if !errors.Is(err, chatgptremote.ErrUncertain) {
		err = errors.Join(err, os.Remove(p.marker))
	}
	switch {
	case err != nil:
		outcome.Status, outcome.Message = "failed", err.Error()
	case wrote:
		outcome.Status, outcome.Message = "updated", "Private remote release version verified in the catalog. ChatGPT loading has not been verified."
	default:
		outcome.Message = "Target version already advertised; no write. Content equivalence has not been verified."
	}
	result.Results[0] = outcome
	return result, err
}
