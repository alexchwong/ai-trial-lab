package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

func railpackFrontend(arch string) string {
	const repo = "ghcr.io/railwayapp/railpack-frontend@sha256:"
	switch arch {
	case "amd64":
		return repo + "6ae26419a40b0c550633a6166efc0342dbaaf0aaa745b92c3ed6713fafb5f984"
	case "arm64":
		return repo + "5c6a082357a88a61bd91158ec88fff080291e9f59a3404f7e9155de862e6575a"
	}
	return ""
}

func (m *Manager) railpackPlan(ctx context.Context, op *Op, archivePath string, plan *contract.BuildPlan) (_ []string, result error) {
	if m.E.Ownership == nil {
		return nil, errors.New("Railpack preparation requires a verified packaged supervisor")
	}
	plan.Strategy, plan.Frontend = "railpack", railpackFrontend(m.Arch)
	if plan.Frontend == "" {
		return nil, errors.New("there is no pinned Railpack frontend for this architecture")
	}
	lockPath, err := release.VerifyDependency("railpack.json", m.PackageDigest)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(lockPath)
	if err != nil {
		return nil, errors.New("the verified package does not contain the Railpack planner")
	}
	var lock struct {
		Version, Platform string
		Archive           string `json:"archive_sha256"`
		Image             string `json:"image_id"`
	}
	if err := contract.DecodeJSON(b, &lock); err != nil || lock.Version != "0.46.1" || lock.Platform != plan.Platform {
		return nil, errors.New("the packaged planner identity is incompatible")
	}
	path := filepath.Join(filepath.Dir(lockPath), "railpack.tar")
	pkg, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	identity, err := engine.ImageArchive(pkg, lock.Platform)
	closeErr := pkg.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return nil, err
	}
	if identity.SHA256 != lock.Archive || identity.ConfigID != lock.Image {
		return nil, errors.New("planner archive does not match its packaged identity")
	}
	plan.PlannerID = identity.ConfigID
	owner := "prepare_" + op.ID
	planRecord, err := contract.Encode(plan)
	if err != nil {
		return nil, err
	}
	if err := m.S.SetSetting("prepare.planner:"+op.ID, string(planRecord), -1); err != nil {
		return nil, err
	}
	id, err := m.E.ImportImageArchive(engine.WithAcquisitionOwner(ctx, owner, op.ID, "planner-image"), path, identity)
	if err != nil {
		return nil, err
	}
	if err := m.SB.EnsureAppNetwork(ctx, owner); err != nil {
		return nil, err
	}
	var planner string
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), cleanupBuildTimeout)
		defer cancel()
		if planner != "" {
			if _, err := m.E.StopAndObserve(cctx, planner); err != nil {
				result = errors.Join(result, err)
				return
			}
			if err := m.E.RemoveStopped(cctx, planner); err != nil {
				result = errors.Join(result, err)
				return
			}
		}
		result = errors.Join(result, m.SB.RemoveAuxiliaryRole(cctx, owner, "egress"), m.E.RemoveNetwork(cctx, sandbox.AppNetwork(owner)))
	}()
	var allow []sandbox.Allow
	for _, d := range plan.Source.Destinations {
		allow = append(allow, sandbox.Allow{Dest: d})
	}
	if err := m.SB.EnsureEgress(ctx, owner, op.ID, allow); err != nil {
		return nil, err
	}
	subdir := plan.Source.Subdirectory
	if subdir == "" {
		subdir = "."
	}
	env := sandbox.ProxyEnv()
	env["HOME"] = "/tmp"
	env["GITHUB_TOKEN"] = ""
	spec := &engine.Spec{
		Name: sandbox.ContainerName(owner, "railpack"), Image: id, Network: sandbox.AppNetwork(owner), Argv: []string{subdir},
		Interactive: true, User: "1000:1000", Env: env, MemoryBytes: 512 << 20, CPUMillis: 1000, PidsLimit: 128, TmpfsBytes: 1 << 30,
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: owner, engine.LabelRole: "railpack-planner", engine.LabelOperation: op.ID},
	}
	tmp, err := os.MkdirTemp(m.Paths.Staging, "railpack-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	planner, err = m.E.Create(ctx, spec, filepath.Join(tmp, "planner.env"))
	if err != nil {
		return nil, err
	}
	if err := m.E.Ownership.CanStart(ctx, planner); err != nil {
		return nil, err
	}
	stream, ok := m.E.R.(engine.Streamer)
	if !ok {
		return nil, errors.New("planner requires an attached engine stream")
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := verifySource(f, plan.ContextDigest); err != nil {
		return nil, err
	}
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	in, out, wait, err := stream.Stream(call, "start", "-a", "-i", planner)
	if err != nil {
		return nil, err
	}
	copied := make(chan error, 1)
	go func() { _, err := io.Copy(in, f); copied <- errors.Join(err, in.Close()) }()
	raw, readErr := io.ReadAll(io.LimitReader(out, 8<<20+1))
	if len(raw) > 8<<20 || readErr != nil {
		cancel()
	}
	out.Close()
	err = errors.Join(wait(), <-copied, readErr)
	if len(raw) > 8<<20 {
		return nil, errors.New("Railpack preparation exceeded its plan size limit")
	}
	if err != nil {
		_, reported, _ := m.E.R.Run(ctx, nil, "logs", "--tail", "20", planner)
		return nil, fmt.Errorf("Railpack preparation failed: %s", redact.String(string(reported[:min(len(reported), 4096)])))
	}
	var reports struct{ Plan, Info json.RawMessage }
	if err := contract.DecodeJSON(raw, &reports); err != nil {
		return nil, err
	}
	effective, bases, err := railpackEffectivePlan(reports.Plan)
	if err != nil {
		return nil, err
	}
	plan.DefinitionDigest = contract.Digest(effective)
	plan.OriginalDigest = contract.Digest(reports.Plan)
	plan.InformationDigest = contract.Digest(reports.Info)
	for _, doc := range []struct {
		digest string
		data   []byte
	}{
		{plan.DefinitionDigest, effective}, {plan.OriginalDigest, reports.Plan}, {plan.InformationDigest, reports.Info},
	} {
		if err := m.S.WriteGeneratedFile(m.railpackPlanPath(doc.digest), op.ID, doc.data, 0600); err != nil {
			return nil, err
		}
	}
	return bases, nil
}

func (m *Manager) railpackPlanPath(digest string) string {
	return filepath.Join(m.Paths.Staging, "railpack-"+strings.TrimPrefix(digest, "sha256:")+".json")
}

func railpackEffectivePlan(raw []byte) ([]byte, []string, error) {
	var plan map[string]any
	if err := contract.DecodeJSON(raw, &plan); err != nil {
		return nil, nil, err
	}
	steps, ok := plan["steps"].([]any)
	if !ok || len(steps) == 0 {
		return nil, nil, errors.New("Railpack generated no build steps")
	}
	if secrets, ok := plan["secrets"].([]any); ok && len(secrets) > 0 {
		return nil, nil, errors.New("source builds cannot use Railpack build secrets")
	}
	for _, step := range steps {
		s, ok := step.(map[string]any)
		if !ok {
			return nil, nil, errors.New("invalid Railpack step")
		}
		// Railpack inserts this wildcard in every normal step. Remove it
		// from the effective plan so the frontend receives no secret selectors.
		if secrets, ok := s["secrets"].([]any); ok && len(secrets) == 1 && secrets[0] == "*" {
			delete(s, "secrets")
		}
		for _, secretKey := range []string{"secrets", "secretEnv"} {
			if value, present := s[secretKey]; present {
				if values, ok := value.([]any); !ok || len(values) != 0 {
					return nil, nil, errors.New("source builds cannot use Railpack build secrets")
				}
			}
		}
		commands, _ := s["commands"].([]any)
		for _, command := range commands {
			entry, ok := command.(map[string]any)
			if !ok {
				return nil, nil, errors.New("expected a structured Railpack command")
			}
			if argv, ok := entry["cmd"].(string); ok {
				entry["cmd"] = "env HTTP_PROXY=http://atl-egress:3128 HTTPS_PROXY=http://atl-egress:3128 http_proxy=http://atl-egress:3128 https_proxy=http://atl-egress:3128 " + argv
			}
		}
	}
	selectors := map[string]bool{}
	var readImages func(any)
	readImages = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			for key, child := range node {
				if image, ok := child.(string); key == "image" && ok && image != "" {
					selectors[image] = true
				}
				readImages(child)
			}
		case []any:
			for _, child := range node {
				readImages(child)
			}
		}
	}
	readImages(plan)
	bases := make([]string, 0, len(selectors))
	for item := range selectors {
		bases = append(bases, item)
	}
	sort.Strings(bases)
	body, err := json.Marshal(plan)
	if err != nil {
		return nil, nil, fmt.Errorf("encode Railpack build plan: %w", err)
	}
	return body, bases, nil
}
