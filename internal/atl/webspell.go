package atl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

const (
	webSpellOwner    = "webspell"
	webSpellPort     = 8765
	webSpellBridge   = "atl_webspell_public"
	webSpellRelay    = "atl-search"
	webSpellSettings = "/etc/atl-webspell/settings.toml"
)

func (l *Lab) deterministicPackage() bool {
	if l.buildIdentity.ManifestDigest == "" {
		return false
	}
	_, err := release.VerifyDependency("webspell.json", l.buildIdentity.ManifestDigest)
	return err == nil
}

func (l *Lab) discoverWebSpell(ctx context.Context, r ops.DiscoveryRequest) (ops.DiscoveryResult, error) {
	result := ops.DiscoveryResult{Candidates: []catalogue.Entry{}}
	query := strings.TrimSpace(r.Query)
	if !r.Approved || query == "" || len(query) > 1000 || r.RouteID != "" || r.Spend != 0 {
		return result, &apiError{Code: "discovery_input", HTTP: 400, Reason: "Review and submit the exact public search text. Search uses the shared Bing backend."}
	}
	pair, err := l.sharedWebEndpoints(ctx)
	if err != nil {
		return result, err
	}
	if err := pair.Verify(ctx); err != nil {
		return result, err
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "web_search_results", "arguments": map[string]string{"query": query, "category": "general"}}})
	if err != nil {
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", pair.MCP, bytes.NewReader(raw))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json,text/event-stream")
	client := &http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return result, errors.New("the local webSpell request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != 200 {
		return result, errors.New("webSpell did not return search results")
	}
	for _, line := range strings.Split(string(body), "\n") {
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			body = []byte(strings.TrimSpace(payload))
			break
		}
	}
	var reply struct {
		Result struct {
			StructuredContent struct {
				Status  string
				Sources []struct {
					URL   string
					Title string
				}
			} `json:"structuredContent"`
		}
	}
	if json.Unmarshal(body, &reply) != nil {
		return result, errors.New("webSpell search response was not recognised")
	}
	data := reply.Result.StructuredContent
	result.Partial = data.Status != "ok"
	result.SearchCount = len(data.Sources)
	for _, source := range data.Sources {
		if contract.CheckHTTPSURL(source.URL) != nil || source.Title == "" {
			continue
		}
		canonical := catalogue.PublicURL(source.URL)
		id := strings.TrimPrefix(contract.Digest([]byte(canonical)), "sha256:")
		result.Candidates = append(result.Candidates, catalogue.Entry{ID: "project-" + id[:16], Name: clip(source.Title, 95),
			Category: "Infrastructure", OfficialURL: canonical, Description: "Public search result. Verify the publisher before selecting an installation source.",
			LinkVerified: false, UseCases: []string{}, AccessOptions: []catalogue.Option{}})
	}
	return result, nil
}

type webSpellPayload struct {
	Version    string `json:"version"`
	Platform   string `json:"platform"`
	ArchiveSHA string `json:"archive_sha256"`
	ImageID    string `json:"image_id"`
}

type sharedWebPlan struct {
	Payload       webSpellPayload `json:"webspell"`
	SearchImage   string          `json:"searxng_image"`
	SearchConfig  string          `json:"searxng_config_sha256"`
	WebConfig     string          `json:"webspell_config_sha256"`
	Name          string          `json:"instance_name"`
	Manifest      string          `json:"manifest_sha256"`
	Destinations  []string        `json:"search_destinations"`
	ArchiveSize   int64           `json:"archive_bytes"`
	SetupRevision string          `json:"setup_revision,omitempty"`
}

func (l *Lab) webSpellFile(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	bin, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	full := filepath.Join(filepath.Dir(bin), "dependencies", name)
	fi, err := os.Lstat(full)
	if err != nil || !fi.Mode().IsRegular() {
		return "", errors.New("verified webSpell package payload is unavailable")
	}
	return full, nil
}

func (l *Lab) sharedPlan(ctx context.Context) (sharedWebPlan, *installer.SearchService, error) {
	var p sharedWebPlan
	if l.buildIdentity.ManifestDigest == "" || l.Eng.Ownership == nil {
		return p, nil, errors.New("webSpell setup requires a verified rollout package and an established lab")
	}
	claim, err := ownership.VerifyEstablished(ctx, l.engineAuthority, l.S)
	if err != nil {
		return p, nil, err
	}
	lockPath, err := release.VerifyDependency("webspell.json", l.buildIdentity.ManifestDigest)
	if err != nil {
		return p, nil, err
	}
	body, err := os.ReadFile(lockPath)
	if err != nil {
		return p, nil, err
	}
	arch := l.Probe().Arch
	platform := "linux/" + arch
	if err := contract.DecodeJSON(body, &p.Payload); err != nil || p.Payload.Platform != platform || p.Payload.Version != "0.2.1" {
		return p, nil, errors.New("webSpell payload is incompatible with the selected engine")
	}
	archivePath, err := l.webSpellFile("webspell.tar")
	if err != nil {
		return p, nil, err
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		return p, nil, err
	}
	search := *l.OC.Search
	search.InstanceName = "ATL-" + claim.LabID
	image, err := search.Image(platform)
	if err != nil {
		return p, nil, err
	}
	p.Name, p.SearchImage, p.SearchConfig = search.InstanceName, image, search.ConfigHash()
	p.WebConfig = contract.Digest(webSpellConfiguration(search.Infra.SearXNG.Port))
	p.SetupRevision, _, err = l.S.GetSetting("shared.webspell.setup_revision")
	if err != nil {
		return p, nil, err
	}
	p.Manifest, p.ArchiveSize = l.buildIdentity.ManifestDigest, fi.Size()
	p.Destinations = search.Infra.SearXNG.Destinations
	return p, &search, nil
}

func (p sharedWebPlan) digest() string {
	raw, _ := json.Marshal(p)
	return contract.Digest(raw)
}

func (l *Lab) admitSharedWeb(ctx context.Context, digest string, owner bool) error {
	l.shutdown.mu.Lock()
	defer l.shutdown.mu.Unlock()
	if l.shutdown.closing || l.shutdown.maintenance != "" || l.shutdown.preparingLeave {
		return shuttingDown()
	}
	plan, search, err := l.sharedPlan(ctx)
	if err != nil {
		return err
	}
	if plan.digest() != digest {
		return &apiError{Code: "shared_plan_changed", HTTP: 409, Reason: "Review the current shared service plan."}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	saved, _, err := l.S.GetSetting("shared.webspell.approved")
	if err != nil {
		return err
	}
	if l.sharedBusy || owner && saved == digest {
		return &apiError{Code: "shared_approval_consumed", HTTP: 409, Reason: "This shared service plan has already been approved."}
	}
	if owner {
		if err := l.S.SetSetting("shared.webspell.approved", digest, -1); err != nil {
			return err
		}
		l.sharedRetries = 0
		l.sharedRetryAfter = time.Time{}
	} else if saved != digest {
		return errors.New("shared services require an approved setup plan")
	}
	l.sharedBusy, l.sharedError = true, ""
	l.shutdown.workers.Add(1)
	go func() {
		defer l.shutdown.workers.Done()
		ctx, cancel := context.WithTimeout(l.ctx, 3*time.Minute)
		defer cancel()
		err := l.runWebSpell(ctx, plan, search)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.sharedBusy = false
		if err != nil {
			l.sharedError = err.Error()
		}
	}()
	return nil
}

func (l *Lab) declineSharedWeb(ctx context.Context, digest string) error {
	l.shutdown.mu.Lock()
	defer l.shutdown.mu.Unlock()
	if l.shutdown.closing || l.shutdown.maintenance != "" || l.shutdown.preparingLeave {
		return shuttingDown()
	}
	plan, _, err := l.sharedPlan(ctx)
	if err != nil {
		return err
	}
	approved, _, err := l.S.GetSetting("shared.webspell.approved")
	if err != nil {
		return err
	}
	if digest != plan.digest() || digest == approved {
		return &apiError{Code: "shared_plan_changed", HTTP: 409, Reason: "Review the current shared service plan."}
	}
	return l.S.SetSetting("shared.webspell.setup_revision", randomHex(16), -1)
}

func (l *Lab) superviseSharedWeb(ctx context.Context) {
	approved, _, err := l.S.GetSetting("shared.webspell.approved")
	if err != nil || approved == "" {
		return
	}
	l.mu.RLock()
	busy, retryAfter := l.sharedBusy, l.sharedRetryAfter
	l.mu.RUnlock()
	if busy {
		return
	}
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	plan, search, err := l.sharedPlan(probe)
	if err != nil || plan.digest() != approved {
		return
	}
	pair, err := l.sharedPair(probe, plan, search)
	if err == nil {
		err = pair.Verify(probe)
	}
	if err == nil {
		err = l.verifyWebSpellPeer(probe, plan, search, sandbox.ContainerName(webSpellOwner, "webspell"))
	}
	l.mu.Lock()
	if err == nil {
		l.sharedRetries, l.sharedRetryAfter, l.sharedError = 0, time.Time{}, ""
		l.mu.Unlock()
		return
	}
	l.sharedError = err.Error()
	if l.sharedRetries >= 3 || time.Now().Before(retryAfter) {
		l.mu.Unlock()
		return
	}
	l.sharedRetryAfter = time.Now().Add(time.Minute << l.sharedRetries)
	l.sharedRetries++
	l.mu.Unlock()
	_ = l.admitSharedWeb(probe, approved, false)
}

func (l *Lab) sharedWebStatus(ctx context.Context) map[string]any {
	p, search, err := l.sharedPlan(ctx)
	if err != nil {
		return map[string]any{"state": "unavailable", "reason": err.Error()}
	}
	digest := p.digest()
	response := map[string]any{"state": "awaiting_approval", "plan": p, "digest": digest}
	approved, _, _ := l.S.GetSetting("shared.webspell.approved")
	if approved != digest {
		if p.SetupRevision != "" {
			response["state"] = "declined"
		}
		return response
	}
	l.mu.RLock()
	busy, setupErr := l.sharedBusy, l.sharedError
	l.mu.RUnlock()
	if busy {
		response["state"] = "starting"
		return response
	}
	if setupErr != "" {
		response["state"] = "degraded"
		response["reason"] = setupErr
		return response
	}
	pair, err := l.sharedPair(ctx, p, search)
	if err != nil {
		response["state"] = "degraded"
		response["reason"] = err.Error()
		return response
	}
	err = pair.Verify(ctx)
	if err == nil {
		err = l.verifyWebSpellPeer(ctx, p, search, sandbox.ContainerName(webSpellOwner, "webspell"))
	}
	if err != nil {
		response["state"] = "degraded"
		response["reason"] = err.Error()
		return response
	}
	response["state"] = "ready"
	if strings.HasPrefix(l.buildIdentity.Target, "windows-") {
		l.mu.RLock()
		proof := l.sharedWindowsDigest
		l.mu.RUnlock()
		if proof != pair.Digest {
			response["state"] = "windows_verification_pending"
			return response
		}
	}
	response["mcp_url"] = pair.MCP
	response["searxng_url"] = pair.SearXNG
	return response
}

func (l *Lab) sharedWebEndpoints(ctx context.Context) (release.SharedWebEndpoints, error) {
	p, search, err := l.sharedPlan(ctx)
	if err != nil {
		return release.SharedWebEndpoints{}, err
	}
	approved, _, err := l.S.GetSetting("shared.webspell.approved")
	if err != nil || approved != p.digest() {
		return release.SharedWebEndpoints{}, errors.New("shared services are awaiting setup")
	}
	return l.sharedPair(ctx, p, search)
}

func (l *Lab) sharedPair(ctx context.Context, p sharedWebPlan, search *installer.SearchService) (release.SharedWebEndpoints, error) {
	mcp, mcpID, webErr := l.observedSharedBinding(ctx, webSpellOwner, webSpellPort, p.digest())
	port, searchID, searchErr := l.observedSharedBinding(ctx, installer.SearchSubject, search.Infra.SearXNG.Port, p.digest())
	if webErr != nil || searchErr != nil || port == mcp {
		return release.SharedWebEndpoints{}, errors.New("Both shared loopback publications could not be observed.")
	}
	pair := release.SharedWebEndpoints{Name: p.Name, MCP: fmt.Sprintf("http://127.0.0.1:%d/mcp", mcp), SearXNG: fmt.Sprintf("http://127.0.0.1:%d", port)}
	pair.Digest = contract.Digest([]byte(strings.Join([]string{p.digest(), p.Name, pair.MCP, pair.SearXNG, mcpID, searchID}, ":")))
	return pair, nil
}

func (l *Lab) runWebSpell(ctx context.Context, p sharedWebPlan, search *installer.SearchService) error {
	image := p.Payload.ImageID
	file, err := l.webSpellFile("webspell.tar")
	if err != nil {
		return err
	}
	archive, err := os.Open(file)
	if err != nil {
		return err
	}
	stage, err := l.S.CreateLocalTemporary(l.Paths.Staging, ".webspell-", "image_import", webSpellOwner)
	if err != nil {
		archive.Close()
		return err
	}
	defer stage.Remove()
	if err := stage.File.Close(); err != nil {
		archive.Close()
		return err
	}
	staged, err := os.OpenFile(stage.Path, os.O_RDWR|os.O_TRUNC, 0600)
	if err != nil {
		archive.Close()
		return err
	}
	copied, copyErr := io.Copy(staged, io.LimitReader(archive, p.ArchiveSize+1))
	closeErr := archive.Close()
	if copied != p.ArchiveSize || errors.Join(copyErr, closeErr) != nil {
		staged.Close()
		return errors.New("webSpell archive changed during staging")
	}
	identity, err := engine.ImageArchive(staged, p.Payload.Platform)
	closeErr = staged.Close()
	if err != nil || closeErr != nil || identity.SHA256 != p.Payload.ArchiveSHA || identity.ConfigID != image {
		return errors.New("webSpell archive does not match its approved identity")
	}
	image, err = l.Eng.ImportImageArchive(engine.WithAcquisitionOwner(ctx, webSpellOwner, p.digest(), "import"), stage.Path, identity)
	if err != nil {
		return err
	}
	if old, err := l.Eng.ContainerState(ctx, installer.SearchContainer()); err == nil && old.Labels["atl.config"] != p.SearchConfig {
		rec := l.bootRecord()
		if rec == nil || rec.SearchService == nil {
			return errors.New("existing search backend has no approved identity")
		}
		if _, err := l.OC.Search.ObserveHistorical(ctx, rec.SearchService.Image, rec.SearchService.ConfigHash); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	if err := l.Eng.Pull(engine.WithAcquisitionOwner(ctx, installer.SearchSubject, p.digest(), "pull"), p.SearchImage); err != nil {
		return err
	}
	if err := search.Ensure(ctx, p.SearchImage, p.digest()); err != nil {
		return err
	}
	if err := l.SB.EnsureAppNetwork(ctx, webSpellOwner); err != nil {
		return err
	}
	if err := l.Eng.EnsureNetwork(ctx, webSpellBridge, false, map[string]string{engine.LabelManaged: "true", engine.LabelApp: webSpellOwner}); err != nil {
		return err
	}
	container := sandbox.ContainerName(webSpellOwner, "webspell")
	configPath := filepath.Join(l.Paths.Config, "webspell.toml")
	settings := webSpellConfiguration(search.Infra.SearXNG.Port)
	if prev, err := os.ReadFile(configPath); err != nil || string(prev) != string(settings) {
		if err := l.S.WriteGeneratedFile(configPath, webSpellOwner, settings, 0644); err != nil {
			return err
		}
	}
	spec := &engine.Spec{Name: container, Image: image, Network: sandbox.AppNetwork(webSpellOwner), ExtraNetworks: []string{webSpellBridge}, User: "1000:1000",
		Aliases: []string{webSpellOwner}, MemoryBytes: 512 << 20, CPUMillis: 1000, PidsLimit: 64, TmpfsBytes: 32 << 20,
		Binds:  []engine.Bind{{Source: configPath, Target: webSpellSettings, ReadOnly: true}},
		Env:    map[string]string{"MCP_SERVER_NAME": p.Name, "MCP_ALLOWED_HOSTS": webSpellOwner},
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: webSpellOwner, engine.LabelRole: "webspell", engine.LabelOperation: p.digest()},
	}
	c, err := l.Eng.ContainerState(ctx, container)
	if errors.Is(err, engine.ErrNotFound) {
		id, err := l.Eng.Create(ctx, spec, filepath.Join(l.Paths.Run, "webspell.env"))
		if err != nil {
			return err
		}
		c, err = l.Eng.ContainerState(ctx, id)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	sameName, envErr := l.Eng.EnvMatches(ctx, c.ID, "MCP_SERVER_NAME", p.Name)
	if envErr != nil || !sameName || l.Eng.Ownership.CanStart(ctx, c.ID) != nil || len(engine.Verify(*c, engine.Expect{ImageID: image, Binds: spec.Binds, Networks: []string{spec.Network, webSpellBridge}})) != 0 {
		return errors.New("webSpell runtime differs from the approved configuration")
	}
	if err := l.SB.VerifySearchLink(ctx, webSpellOwner, webSpellOwner, installer.SearchSubject, installer.SearchContainer(), search.Infra.SearXNG.Port); err != nil {
		if err := l.SB.EnsureLinkRole(ctx, sandbox.SearchLinkRole, webSpellOwner, webSpellOwner, installer.SearchSubject, webSpellRelay, installer.SearchContainer(), search.Infra.SearXNG.Port, p.digest()); err != nil {
			return err
		}
	}
	if !c.Running {
		if err := l.Eng.Start(ctx, c.ID); err != nil {
			return err
		}
	}
	if err := l.verifyWebSpellPeer(ctx, p, search, c.ID); err != nil {
		return err
	}
	for _, svc := range []struct {
		owner, target string
		port          int
	}{
		{webSpellOwner, webSpellOwner, webSpellPort}, {installer.SearchSubject, "searxng", search.Infra.SearXNG.Port},
	} {
		if _, err := l.sharedPublication(ctx, svc.owner, svc.target, svc.port, p.digest()); err != nil {
			return err
		}
	}
	return nil
}

func webSpellConfiguration(port int) []byte {
	return []byte(fmt.Sprintf("[search]\nsearxng_url = \"http://%s:%d\"\nsafesearch = 1\n", webSpellRelay, port))
}

func (l *Lab) verifyWebSpellPeer(ctx context.Context, p sharedWebPlan, search *installer.SearchService, container string) error {
	observed, err := l.Eng.ContainerState(ctx, container)
	if err != nil || !observed.Running || observed.Labels[engine.LabelApp] != webSpellOwner ||
		observed.Labels[engine.LabelRole] != "webspell" || observed.Labels[engine.LabelOperation] != p.digest() {
		return errors.New("the approved webSpell container is unavailable")
	}
	expected := engine.Expect{
		Binds:    []engine.Bind{{Source: filepath.Join(l.Paths.Config, "webspell.toml"), Target: webSpellSettings, ReadOnly: true}},
		Networks: []string{sandbox.AppNetwork(webSpellOwner), webSpellBridge},
	}
	if mismatches := engine.Verify(*observed, expected); len(mismatches) != 0 {
		return errors.New("the mounted webSpell settings or its network changed")
	}
	port := search.Infra.SearXNG.Port
	if err := l.SB.VerifySearchLink(ctx, webSpellOwner, webSpellOwner, installer.SearchSubject, installer.SearchContainer(), port); err != nil {
		return err
	}
	const verify = `
import hashlib
import json
import sys
import urllib.request
from pathlib import Path
from webspell.settings import load_settings

path, backend, name, digest = sys.argv[1:]
assert "sha256:" + hashlib.sha256(Path(path).read_bytes()).hexdigest() == digest
assert load_settings(path).search.searxng_url == backend
client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
with client.open(backend + "/healthz", timeout=4) as health:
    assert health.status == 200
with client.open(backend + "/config", timeout=4) as config:
    assert json.load(config)["instance_name"] == name
`
	_, _, err = l.Eng.R.Run(ctx, nil, "exec", observed.ID, "python", "-c", verify,
		webSpellSettings, fmt.Sprintf("http://%s:%d", webSpellRelay, port), p.Name, p.WebConfig)
	return err
}

func (l *Lab) sharedPublication(ctx context.Context, owner, target string, port int, operation string) (int, error) {
	name := sandbox.ContainerName(owner, "shared-publish")
	network := sandbox.AppNetwork(owner)
	if err := l.Eng.EnsureNetwork(ctx, sandbox.EdgeNetwork, false, map[string]string{engine.LabelManaged: "true", engine.LabelApp: "atl"}); err != nil {
		return 0, err
	}
	c, err := l.Eng.ContainerState(ctx, name)
	if err == nil && c.Labels[engine.LabelOperation] != operation {
		if c.Labels[engine.LabelApp] != owner || c.Labels[engine.LabelRole] != "shared-publish" ||
			l.Eng.Ownership.CanStart(ctx, c.ID) != nil {
			return 0, errors.New("the previous shared publication ownership could not be verified")
		}
		if _, err := l.Eng.StopAndObserve(ctx, c.ID); err != nil {
			return 0, err
		}
		if err := l.Eng.RemoveStopped(ctx, c.ID); err != nil {
			return 0, err
		}
		err = engine.ErrNotFound
	}
	if errors.Is(err, engine.ErrNotFound) {
		spec := &engine.Spec{Name: name, Image: l.HelperImage, Network: sandbox.EdgeNetwork, ExtraNetworks: []string{network},
			Argv:    []string{"forward", "--listen", ":" + strconv.Itoa(port), "--to", target + ":" + strconv.Itoa(port)},
			Publish: []engine.Publish{{ContainerPort: port}}, MemoryBytes: 64 << 20, PidsLimit: 64, TmpfsBytes: 1 << 20,
			Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: owner, engine.LabelRole: "shared-publish", engine.LabelOperation: operation}}
		id, err := l.Eng.Create(ctx, spec, "")
		if err != nil {
			return 0, err
		}
		c, err = l.Eng.ContainerState(ctx, id)
		if err != nil {
			return 0, err
		}
	} else if err != nil {
		return 0, err
	}
	if l.Eng.Ownership.CanStart(ctx, c.ID) != nil || c.Labels[engine.LabelOperation] != operation || c.Labels[engine.LabelApp] != owner || c.Labels[engine.LabelRole] != "shared-publish" ||
		len(engine.Verify(*c, engine.Expect{Networks: []string{sandbox.EdgeNetwork, network}, Ports: []string{fmt.Sprintf("127.0.0.1:0->%d/tcp", port)}})) != 0 {
		return 0, errors.New("shared publication does not match the approved loopback binding")
	}
	if !c.Running {
		if err := l.Eng.Start(ctx, c.ID); err != nil {
			return 0, err
		}
	}
	assigned, _, err := l.observedSharedBinding(ctx, owner, port, operation)
	return assigned, err
}

func (l *Lab) observedSharedBinding(ctx context.Context, owner string, port int, operation string) (int, string, error) {
	c, err := l.Eng.ContainerState(ctx, sandbox.ContainerName(owner, "shared-publish"))
	if err != nil {
		return 0, "", err
	}
	if !c.Running || c.Labels[engine.LabelOperation] != operation || len(c.AssignedPorts) != 1 {
		return 0, "", errors.New("shared service has no observed loopback publication")
	}
	raw, ok := strings.CutPrefix(c.AssignedPorts[0], "127.0.0.1:")
	raw, match := strings.CutSuffix(raw, fmt.Sprintf("->%d/tcp", port))
	if assigned, err := strconv.Atoi(raw); ok && match && err == nil && assigned > 0 && assigned <= 65535 {
		return assigned, c.ID, nil
	}
	return 0, "", errors.New("shared service has an unexpected published address")
}
