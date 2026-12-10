package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func (m *Manager) builtImagePath(digest string) string {
	return filepath.Join(m.Paths.Staging, "image-"+strings.TrimPrefix(digest, "sha256:")+".tar")
}

type buildReceipt struct {
	Schema      string `json:"schema_version"`
	Operation   string `json:"operation_id"`
	App         string `json:"app_id"`
	Engine      string `json:"engine_id"`
	Proposal    string `json:"proposal_digest"`
	Archive     string `json:"archive_digest"`
	Image       string `json:"image_id"`
	EngineImage string `json:"engine_image_id"`
	Platform    string `json:"platform"`
	Size        int64  `json:"archive_bytes"`
	CompletedAt string `json:"completed_at"`
}

// Selected at build time for the verified supervisor packaged for Windows/WSL.
var packageWorkerSnapshotter = "native"

const cleanupBuildTimeout = 60 * time.Second
const cleanupRailpackBuildTimeout = 4 * time.Minute

func sourceWorkerTimeout(source contract.BuildSource) time.Duration {
	if source.BuildTimeoutSeconds > 0 {
		return time.Duration(source.BuildTimeoutSeconds) * time.Second
	}
	return 30 * time.Minute
}

func sourceBuildCleanupTimeout(strategy string) time.Duration {
	if strategy == "railpack" {
		return cleanupRailpackBuildTimeout
	}
	return cleanupBuildTimeout
}

func buildPolicy(plan *contract.BuildPlan) ([]byte, error) {
	type selector struct {
		Identifier string `json:"identifier"`
		Match      int    `json:"match_type"`
	}
	type rule struct {
		Action   int       `json:"action"`
		Selector selector  `json:"selector"`
		Update   *selector `json:"updates,omitempty"`
	}
	rules := []rule{{Action: 1, Selector: selector{Identifier: "*", Match: 0}}}
	for _, allow := range []string{"local://context", "local://dockerfile", "docker-image://" + plan.Frontend} {
		rules = append(rules, rule{Action: 0, Selector: selector{Identifier: allow, Match: 1}})
	}
	for _, image := range plan.Images {
		src, dst := "docker-image://"+image.Selector, "docker-image://"+image.Ref
		rules = append(rules, rule{Action: 0, Selector: selector{Identifier: dst, Match: 1}})
		if src != dst {
			rules = append(rules, rule{Action: 2, Selector: selector{Identifier: src, Match: 1}, Update: &selector{Identifier: dst}})
		}
	}
	return json.Marshal(struct {
		Version int    `json:"version"`
		Rules   []rule `json:"rules"`
	}{1, rules})
}

func (m *Manager) executeBuild(ctx context.Context, st *execState) {
	if err := m.stillApproved(st); err != nil {
		return
	}
	if _, _, err := m.S.DB.Exec(`INSERT INTO operation_step(operation_id,revision,step_id,seq,action,ownership_label,state,started_at)
VALUES(?,?, 'build',1,'build_source',?,'intent',?)`, st.op.ID, st.rev, st.digest, store.Now()); err != nil {
		m.recordJournalFailure(st.op.ID, err)
		return
	}
	m.step(st.op.ID, "building_source")
	receipt, err := m.solveSource(ctx, st)
	if err != nil {
		if errors.Is(err, errJournalUnavailable) || errors.Is(err, engine.ErrOwnershipJournal) {
			m.recordJournalFailure(st.op.ID, err)
			return
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}
		if _, _, recordErr := m.S.DB.Exec("UPDATE operation_step SET state='failed',error=?,finished_at=? WHERE operation_id=? AND revision=? AND step_id='build'", redact.String(err.Error()), store.Now(), st.op.ID, st.rev); recordErr != nil {
			m.recordJournalFailure(st.op.ID, recordErr)
			return
		}
		m.fail(st.op.ID, Failed, "source_build_failed", err.Error())
		return
	}
	if err := m.stillApproved(st); err != nil {
		return
	}
	p, err := m.runtimeProposal(st.op, contract.Artifact{ID: "image", Kind: "local_image", Source: receipt.Image, Digest: &receipt.Image, SizeBytes: &receipt.Size}, receipt.Image, receipt.Archive)
	if err != nil {
		m.recordJournalFailure(st.op.ID, err)
		return
	}
	p.Estimates.InstalledBytes = &receipt.Size
	p.Estimates.DownloadBytes = nil
	raw, err := contract.Encode(p)
	if err == nil {
		err = m.saveProposal(st.op, raw, receipt)
	}
	if err != nil {
		m.recordJournalFailure(st.op.ID, err)
	}
}

func (m *Manager) solveSource(ctx context.Context, st *execState) (receipt *buildReceipt, result error) {
	plan := st.p.Build
	if m.E.Ownership == nil {
		return nil, errors.New("source builds require verified package and lab ownership")
	}
	owner := "build_" + st.op.ID
	cleanupRequired := plan.Strategy == "railpack"
	if cleanupRequired {
		owner = "prepare_" + st.op.ID
	}
	volume := "atl_" + owner + "_state"
	var worker string
	defer func() {
		if !cleanupRequired {
			return
		}
		m.step(st.op.ID, "cleaning_build_resources")
		cleanup, cancel := context.WithTimeout(context.Background(), sourceBuildCleanupTimeout(plan.Strategy))
		defer cancel()
		if err := m.cleanBuild(cleanup, owner, worker, volume); err != nil {
			result = errors.Join(result, fmt.Errorf("%w: cleanup build resources: %v", errJournalUnavailable, err))
		}
	}()
	snapshotter := plan.WorkerSnapshotter
	if snapshotter == "" {
		snapshotter = "native"
	}
	if snapshotter != packageWorkerSnapshotter {
		return nil, errors.New("the approved build worker profile has changed; prepare and approve the build again")
	}
	expectedFrontend := dockerfileFrontend(m.Arch)
	if plan.Strategy == "railpack" {
		expectedFrontend = railpackFrontend(m.Arch)
	}
	if plan.Platform != "linux/"+m.Arch || plan.Worker != engine.BuildWorkerImage(m.Arch) || plan.Frontend != expectedFrontend {
		return nil, errors.New("the approved build infrastructure has changed")
	}
	probe := m.E.Probe(ctx)
	if !probe.Local || !probe.Reachable || probe.Arch != m.Arch || probe.OS != "linux" || !strings.HasPrefix(probe.Endpoint, "unix://") {
		return nil, errors.New("source builds require a verified local Linux Docker socket")
	}
	buildctl, err := release.VerifyDependency("buildctl", m.PackageDigest)
	if err != nil {
		return nil, err
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		return nil, err
	}
	docker, err = filepath.EvalSymlinks(docker)
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(m.Paths.Staging, "atl-build-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	buildInputs := filepath.Join(root, "source")
	if err := os.Mkdir(buildInputs, 0700); err != nil {
		return nil, err
	}
	if err := unpackSource(ctx, m.sourcePath(plan.ContextDigest), plan.ContextDigest, buildInputs); err != nil {
		return nil, err
	}
	dir, file, err := dockerfileContext(buildInputs, plan.Source)
	if err != nil {
		return nil, err
	}
	definitions := dir
	var body []byte
	if plan.Strategy == "railpack" {
		definitions = filepath.Join(root, "plan")
		if err := os.Mkdir(definitions, 0700); err != nil {
			return nil, err
		}
		file = "railpack-plan.json"
		body, err = os.ReadFile(m.railpackPlanPath(plan.DefinitionDigest))
		if err == nil {
			err = os.WriteFile(filepath.Join(definitions, file), body, 0600)
		}
	} else {
		body, err = inspectDockerfile(filepath.Join(dir, file))
	}
	if err != nil || contract.Digest(body) != plan.DefinitionDigest {
		return nil, errors.New("the approved Dockerfile changed")
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		return nil, err
	}
	if err := os.Symlink(docker, filepath.Join(bin, "docker")); err != nil {
		return nil, err
	}
	for _, d := range []string{"home", "docker"} {
		if err := os.Mkdir(filepath.Join(root, d), 0700); err != nil {
			return nil, err
		}
	}
	env := []string{"HOME=" + filepath.Join(root, "home"), "DOCKER_CONFIG=" + filepath.Join(root, "docker"), "PATH=" + bin, "DOCKER_HOST=" + probe.Endpoint, "BUILDKIT_NO_CLIENT_TOKEN=1"}
	hostClient := func(call context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(call, buildctl, args...)
		cmd.Env = env
		cmd.Dir = root
		return cmd
	}
	idCmd := exec.CommandContext(ctx, filepath.Join(bin, "docker"), "info", "--format", "{{.ID}}")
	idCmd.Env = env
	checkID, err := idCmd.Output()
	engineID, idErr := m.E.ID(ctx)
	if err != nil || idErr != nil || engineID == "" || strings.TrimSpace(string(checkID)) != engineID {
		return nil, errors.New("build client and supervisor selected different Docker engines")
	}
	ctx, cancel := context.WithTimeout(ctx, sourceWorkerTimeout(plan.Source))
	defer cancel()
	scope := map[string]string{engine.LabelManaged: "true", engine.LabelApp: owner, engine.LabelRole: engine.BuildWorkerRole, engine.LabelOperation: st.op.ID}
	name := sandbox.ContainerName(owner, "worker")
	m.step(st.op.ID, "acquiring_build_worker")
	if err := m.E.Pull(engine.WithAcquisitionOwner(ctx, owner, st.op.ID, "worker-image"), plan.Worker); err != nil {
		return nil, err
	}
	if plan.Strategy != "railpack" {
		if err := m.SB.EnsureAppNetwork(ctx, owner); err != nil {
			return nil, err
		}
		cleanupRequired = true
	}
	var allow []sandbox.Allow
	for _, dest := range plan.Source.Destinations {
		allow = append(allow, sandbox.Allow{Dest: dest})
	}
	if plan.Strategy != "railpack" {
		if err := m.SB.EnsureBuildEgress(ctx, owner, st.op.ID, allow); err != nil {
			return nil, err
		}
	}
	var buildProxy, proxyID string
	if len(allow) != 0 {
		ip, id, err := m.buildEgress(ctx, owner, st.op.ID, plan.ProxyContainerID, plan.Strategy == "railpack")
		if plan.Strategy == "railpack" && (plan.ProxyContainerID == "" || ip != plan.ProxyIP) {
			return nil, errors.Join(err, errors.New("the approved Railpack proxy address or container changed; prepare a new build plan"))
		}
		if err != nil {
			return nil, err
		}
		buildProxy = buildProxyURL(ip)
		proxyID = id
	}
	if err := m.E.EnsureVolume(ctx, volume, scope); err != nil {
		return nil, err
	}
	caps, _, err := m.E.R.Run(ctx, nil, "info", "--format", "{{json .SecurityOptions}}")
	if err != nil {
		return nil, err
	}
	memory, cpu := int64(4<<30), int64(2000)
	if limit := st.p.Limits.MemoryMaxBytes; limit != nil && *limit < memory {
		memory = *limit
	}
	if limit := st.p.Limits.CPUMaxMillis; limit != nil && *limit < cpu {
		cpu = *limit
	}
	var workerEnv map[string]string
	if buildProxy != "" {
		workerEnv = sandbox.ProxyEnv()
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			workerEnv[name] = buildProxy
		}
	}
	spec := &engine.Spec{Name: name, Image: plan.Worker, Network: sandbox.AppNetwork(owner), User: "1000:1000", WritableRoot: true,
		BuildWorker: true, WorkerAppArmor: strings.Contains(string(caps), "apparmor"), Argv: []string{"--oci-worker-snapshotter=" + snapshotter},
		MemoryBytes: memory, CPUMillis: cpu, PidsLimit: 256, TmpfsBytes: 64 << 20, Env: workerEnv,
		Volumes: []engine.VolumeMount{{Name: volume, Target: engine.BuildWorkerState}}, Labels: scope}
	m.step(st.op.ID, "creating_build_worker")
	worker, err = m.E.Create(ctx, spec, filepath.Join(root, "worker.env"))
	if err != nil {
		return nil, err
	}
	if err := m.E.Start(ctx, worker); err != nil {
		return nil, err
	}
	m.step(st.op.ID, "connecting_build_worker")
	addr := "docker-container://" + worker
	workerCtx, done := context.WithTimeout(ctx, 20*time.Second)
	for {
		probeCmd := hostClient(workerCtx, "--addr", addr, "debug", "workers", "--verbose")
		if output, err := probeCmd.Output(); err == nil {
			if !workerReportsProfile(string(output), snapshotter) {
				done()
				return nil, errors.New("the bound BuildKit worker did not report the approved OCI snapshotter and process sandbox")
			}
			break
		}
		select {
		case <-workerCtx.Done():
			done()
			return nil, errors.New("the rootless BuildKit worker did not become ready under the approved profile")
		case <-time.After(400 * time.Millisecond):
		}
	}
	done()
	if os.Getenv("AILAB_WINDOWS_START_ID") != "" {
		fmt.Printf("ATL_BUILD_WORKER operation=%s snapshotter=%s executor=oci sandbox=enabled\n", st.op.ID, snapshotter)
	}
	policy, err := buildPolicy(plan)
	if err != nil {
		return nil, err
	}
	policyPath := filepath.Join(root, "policy.json")
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		return nil, err
	}
	export := filepath.Join(root, "image.tar")
	args := []string{"--addr", addr, "build", "--frontend", "gateway.v0", "--opt", "source=" + plan.Frontend, "--opt", "platform=" + plan.Platform,
		"--opt", "filename=" + file, "--local", "context=" + dir, "--local", "dockerfile=" + definitions, "--source-policy-file", policyPath,
		"--output", "type=docker,dest=" + export}
	if plan.Source.Target != "" {
		args = append(args, "--opt", "target="+plan.Source.Target)
	}
	if plan.Strategy == "dockerfile" {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			args = append(args, "--opt", "build-arg:"+name+"="+buildProxy)
		}
		args = append(args, "--opt", "build-arg:NO_PROXY=", "--opt", "build-arg:no_proxy=")
	}
	m.step(st.op.ID, "solving_source")
	diagnostics := &boundedBuildLog{}
	var buildOutput io.Writer = diagnostics
	traceRailpack := plan.Strategy == "railpack" && os.Getenv("AILAB_WINDOWS_START_ID") != ""
	if traceRailpack {
		progress := &railpackProgress{operation: st.op.ID, steps: make(map[string]string)}
		diagnostics = &progress.boundedBuildLog
		buildOutput = progress
		args = append(args, "--progress", "plain")
	}
	cmd := hostClient(ctx, args...)
	cmd.Stderr, cmd.Stdout = buildOutput, buildOutput
	if err := cmd.Run(); err != nil {
		solveErr := fmt.Errorf("BuildKit solve failed: %w: %s", errors.Join(err, ctx.Err()), redact.String(string(diagnostics.body)))
		if proxyID != "" {
			observation, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			proxy, inspectErr := m.E.ContainerState(observation, proxyID)
			cancel()
			if inspectErr != nil {
				solveErr = errors.Join(solveErr, fmt.Errorf("build proxy observation: %w", inspectErr))
			} else {
				solveErr = errors.Join(solveErr, fmt.Errorf("build proxy state=%s exit=%d oom_killed=%t", proxy.State, proxy.ExitCode, proxy.OOMKilled))
			}
		}
		return nil, solveErr
	}
	if traceRailpack && proxyID != "" {
		observe, cancel := context.WithTimeout(ctx, 5*time.Second)
		stdout, stderr, err := m.E.R.Run(observe, nil, "logs", "--tail", "80", proxyID)
		cancel()
		registry := "unavailable"
		if err == nil {
			registry = "not_observed"
			for _, line := range strings.Split(string(stdout)+"\n"+string(stderr), "\n") {
				if strings.HasSuffix(strings.TrimSpace(line), " allow CONNECT registry.npmjs.org:443") {
					registry = "observed"
					break
				}
			}
		}
		fmt.Printf("ATL_RAILPACK_NPM_PROXY operation=%s result=%s\n", st.op.ID, registry)
	}
	m.step(st.op.ID, "validating_build_archive")
	f, err := os.Open(export)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	image, err := engine.ImageArchive(f, plan.Platform)
	closeErr := errors.Join(f.Sync(), f.Close())
	if err := errors.Join(err, closeErr); err != nil {
		return nil, err
	}
	if buildProxy != "" {
		for _, variable := range image.RuntimeEnv {
			if strings.Contains(variable, buildProxy) {
				return nil, errors.New("the exported image runtime environment contains the build proxy")
			}
		}
	}
	digest := "sha256:" + image.SHA256
	if err := m.publishBuiltArchive(st.op.ID, digest, export, fi); err != nil {
		return nil, fmt.Errorf("%w: could not record the exact build archive: %v", errJournalUnavailable, err)
	}
	if err := m.stillApproved(st); err != nil {
		return nil, err
	}
	m.step(st.op.ID, "importing_build_archive")
	observed, err := m.importBuilt(ctx, st.op.AppID, st.op.ID, digest, image.ConfigID, plan.Platform)
	if err != nil {
		return nil, err
	}
	return &buildReceipt{"atl.build/1", st.op.ID, st.op.AppID, engineID, st.digest, digest, image.ConfigID, observed, plan.Platform, fi.Size(), store.Now()}, nil
}

func workerReportsProfile(output, snapshotter string) bool {
	const prefix = "org.mobyproject.buildkit.worker."
	expected := map[string]string{
		"ID": "", prefix + "executor": "oci", prefix + "snapshotter": snapshotter, prefix + "oci.process-mode": "sandbox",
	}
	for _, line := range strings.Split(output, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		want, relevant := expected[key]
		if !relevant {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" || value == "-" || (want != "" && value != want) {
			return false
		}
		expected[key] = "-"
	}
	for _, value := range expected {
		if value != "-" {
			return false
		}
	}
	return true
}

func (m *Manager) cleanBuild(ctx context.Context, owner, worker, volume string) error {
	relayErr := m.SB.RemoveAuxiliaryRole(ctx, owner, "egress")
	if worker != "" {
		if _, err := m.E.StopAndObserve(ctx, worker); err != nil {
			if _, err := m.E.ContainRuntime(ctx, worker); err != nil {
				return errors.Join(relayErr, err)
			}
		}
		if err := m.E.RemoveStopped(ctx, worker); err != nil {
			return errors.Join(relayErr, err)
		}
	}
	networkErr := m.closeBuildNetwork(ctx, owner)
	volumeErr := m.E.RemoveVolume(ctx, volume)
	if errors.Is(volumeErr, engine.ErrNotFound) {
		volumeErr = nil
	}
	return errors.Join(relayErr, networkErr, volumeErr)
}

func (m *Manager) closeBuildNetwork(ctx context.Context, owner string) error {
	id, err := m.SB.AppNetworkIdentity(ctx, owner)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return m.SB.RemoveAppNetwork(ctx, owner, id)
}

func (m *Manager) importBuilt(ctx context.Context, app, op, digest, id, platform string) (string, error) {
	path := m.builtImagePath(digest)
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	identity, err := engine.ImageArchive(f, platform)
	closeErr := f.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return "", err
	}
	if "sha256:"+identity.SHA256 != digest || identity.ConfigID != id {
		return "", errors.New("saved image archive differs from the approved bytes")
	}
	return m.E.ImportImageArchive(engine.WithAcquisitionOwner(ctx, app, op, "import"), path, identity)
}

type boundedBuildLog struct{ body []byte }

func (w *boundedBuildLog) Write(p []byte) (int, error) {
	if len(p) >= MaxStepOutput {
		w.body = append(w.body[:0], p[len(p)-MaxStepOutput:]...)
		return len(p), nil
	}
	if excess := len(w.body) + len(p) - MaxStepOutput; excess > 0 {
		w.body = w.body[:copy(w.body, w.body[excess:])]
	}
	w.body = append(w.body, p...)
	return len(p), nil
}
