package ops

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

const sourceMaxBytes = 256 << 20
const sourceExpandedMaxBytes = 1 << 30

var buildDestination = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*\.[a-zA-Z0-9.-]+:(443|80)$`)
var githubSourceName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,99}$`)
var githubSourceRef = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./-]{0,199}$`)
var archiveCommitComment = regexp.MustCompile(`^[a-f0-9]{40}$`)

var buildTarget = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func dockerfileFrontend(arch string) string {
	const repo = "docker.io/docker/dockerfile@sha256:"
	switch arch {
	case "amd64":
		return repo + "1577eae1bcd3ae4df686bc36e2222a194385c304c2f35335e9229f988e4d248f"
	case "arm64":
		return repo + "91d8edf78868ed98df4d6aad9581e63696d72b1c05a821959e5824a0432c5120"
	}
	return ""
}

func (m *Manager) sourcePath(digest string) string {
	return filepath.Join(m.Paths.Staging, "source-"+strings.TrimPrefix(digest, "sha256:")+".tar.gz")
}

type githubSourceReceipt struct {
	Reference string               `json:"reference"`
	Commit    string               `json:"commit"`
	Source    contract.BuildSource `json:"source"`
}

func (m *Manager) pinGitHubSource(ctx context.Context, opID string, src *contract.BuildSource) (string, error) {
	key := "prepare.github:" + opID
	raw, version, err := m.S.GetSetting(key)
	if err != nil {
		return "", err
	}
	if raw != "" {
		var prior githubSourceReceipt
		if err := contract.DecodeJSON([]byte(raw), &prior); err != nil {
			return "", err
		}
		if prior.Reference != src.URL || !archiveCommitComment.MatchString(prior.Commit) {
			return "", errors.New("the source reference changed after preparation")
		}
		*src = prior.Source
		return prior.Commit, nil
	}
	reference := src.URL
	commit, err := m.resolveGitHubSource(ctx, src)
	if err != nil {
		return "", err
	}
	body, err := contract.Encode(githubSourceReceipt{reference, commit, *src})
	if err != nil {
		return "", err
	}
	return commit, m.S.SetSetting(key, string(body), version)
}

func (m *Manager) resolveGitHubSource(ctx context.Context, src *contract.BuildSource) (string, error) {
	u, err := url.Parse(src.URL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("provide a GitHub repository or ref URL, or a public archive with its SHA-256 digest")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || !githubSourceName.MatchString(parts[0]) || !githubSourceName.MatchString(parts[1]) || strings.HasSuffix(parts[1], ".git") {
		return "", errors.New("invalid GitHub repository")
	}
	ref := "HEAD"
	if len(parts) != 2 {
		if len(parts) < 4 || parts[2] != "tree" {
			return "", errors.New("select a GitHub repository or its tree ref and enter the application subdirectory separately")
		}
		ref = strings.Join(parts[3:], "/")
	}
	if !githubSourceRef.MatchString(ref) || strings.Contains(ref, "..") || strings.Contains(ref, "//") ||
		src.Subdirectory != "" && (!filepath.IsLocal(src.Subdirectory) || strings.Contains(src.Subdirectory, "\\")) {
		return "", errors.New("invalid GitHub reference or application subdirectory")
	}
	repo := parts[0] + "/" + parts[1]
	client := m.Fetch.PublicClient("https://api.github.com")
	request, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/repos/"+repo+"/commits/"+url.PathEscape(ref), nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.github.sha")
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub could not resolve the selected ref (HTTP %d)", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(body))
	if !archiveCommitComment.MatchString(commit) {
		var metadata struct {
			SHA string `json:"sha"`
		}
		if err := json.Unmarshal(body, &metadata); err != nil || !archiveCommitComment.MatchString(metadata.SHA) {
			return "", errors.New("GitHub did not return an immutable commit")
		}
		commit = metadata.SHA
	}
	src.URL = "https://codeload.github.com/" + repo + "/tar.gz/" + commit
	return commit, nil
}

func (m *Manager) saveSource(ctx context.Context, op *Op, src *contract.BuildSource) (string, error) {
	if src.ArchiveDigest != "" {
		p := m.sourcePath(src.ArchiveDigest)
		if f, err := os.Open(p); err == nil {
			defer f.Close()
			return p, verifySource(f, src.ArchiveDigest)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	u, err := url.Parse(src.URL)
	if err != nil || u.Port() != "" || u.Scheme != "https" {
		return "", errors.New("a source archive needs a public HTTPS URL")
	}
	origins := []string{u.Scheme + "://" + u.Host}
	if u.Hostname() == "github.com" {
		origins = append(origins, "https://codeload.github.com", "https://release-assets.githubusercontent.com")
	}
	receipt, err := contract.Encode(struct {
		Operation                                  string
		Source                                     contract.BuildSource
		Destinations                               []string
		MaxBytes, ExpandedMaxBytes, TimeoutSeconds int
	}{op.ID, *src, origins, sourceMaxBytes, sourceExpandedMaxBytes, 180})
	if err != nil {
		return "", err
	}
	if err = m.S.SetSetting("prepare.source:"+op.ID, string(receipt), -1); err != nil {
		return "", err
	}
	client := m.Fetch.PublicClient(origins...)
	req, err := http.NewRequestWithContext(ctx, "GET", src.URL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength > sourceMaxBytes {
		return "", errors.New("the source archive is unavailable or exceeds 256 MiB")
	}
	stage, err := m.S.CreateLocalTemporary(m.Paths.Staging, ".source-", "build_source", op.ID)
	if err != nil {
		return "", err
	}
	defer stage.Remove()
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(stage.File, h), io.LimitReader(resp.Body, sourceMaxBytes+1))
	err = errors.Join(copyErr, stage.File.Sync(), stage.File.Close())
	digest := fmt.Sprintf("sha256:%x", h.Sum(nil))
	if err != nil || n > sourceMaxBytes || src.ArchiveDigest != "" && digest != src.ArchiveDigest {
		return "", errors.New("the source archive does not match its approved digest and size limit")
	}
	src.ArchiveDigest = digest
	p := m.sourcePath(digest)
	if err := store.PublishTemporary(stage.Path, p); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return p, nil
}

func verifySource(f *os.File, digest string) error {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, sourceMaxBytes+1))
	if err != nil || n > sourceMaxBytes || fmt.Sprintf("sha256:%x", h.Sum(nil)) != digest {
		return errors.New("the retained source archive has changed")
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

func unpackSource(ctx context.Context, path, digest, root string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := verifySource(f, digest); err != nil {
		return err
	}
	z, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer z.Close()
	bounded := &io.LimitedReader{R: z, N: sourceExpandedMaxBytes + 1}
	tr := tar.NewReader(bounded)
	safe, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer safe.Close()
	seen := map[string]bool{}
	for count := 0; ; count++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if _, err := io.Copy(io.Discard, bounded); err != nil {
				return err
			}
			if bounded.N == 0 {
				return errors.New("expanded source exceeds 1 GiB")
			}
			return nil
		}
		if err != nil {
			return err
		}
		// GitHub's immutable source archives carry a PAX commit comment.
		// No global filesystem attributes are accepted.
		if h.Typeflag == tar.TypeXGlobalHeader && count == 0 &&
			len(h.PAXRecords) == 1 && archiveCommitComment.MatchString(h.PAXRecords["comment"]) {
			continue
		}
		name := strings.TrimSuffix(h.Name, "/")
		if count >= 20000 || !filepath.IsLocal(name) || filepath.ToSlash(filepath.Clean(name)) != name ||
			strings.Contains(name, "\\") || seen[name] || name == "." || strings.Contains("/"+name+"/", "/.git/") {
			return errors.New("source archive contains an excessive, duplicate or unsafe path")
		}
		seen[name] = true
		switch h.Typeflag {
		case tar.TypeDir:
			if err := makeSourceDirs(safe, name); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := makeSourceDirs(safe, filepath.Dir(name)); err != nil {
				return err
			}
			f, err := safe.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600|os.FileMode(h.Mode)&0100)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		default:
			return errors.New("source archive must contain only directories and regular files")
		}
	}
}

func makeSourceDirs(root *os.Root, dir string) error {
	if dir == "." {
		return nil
	}
	if err := makeSourceDirs(root, filepath.Dir(dir)); err != nil {
		return err
	}
	if err := root.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func dockerfileContext(dir string, src contract.BuildSource) (string, string, error) {
	subdir := src.Subdirectory
	if subdir == "" {
		subdir = "."
	}
	dockerfile := src.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	if !filepath.IsLocal(subdir) || dockerfile != filepath.Base(dockerfile) ||
		!filepath.IsLocal(dockerfile) || src.Target != "" && !buildTarget.MatchString(src.Target) {
		return "", "", errors.New("choose a source subdirectory, Dockerfile basename and optional target")
	}
	return filepath.Join(dir, subdir), dockerfile, nil
}

func inspectDockerfile(file string) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(body) == 0 || len(body) > 1<<20 {
		return nil, errors.New("Dockerfile must contain at most 1 MiB")
	}
	lines := bufio.NewScanner(strings.NewReader(string(body)))
	for lines.Scan() {
		line := strings.ToLower(strings.TrimSpace(lines.Text()))
		if !strings.HasPrefix(line, "#") {
			continue
		}
		directive := strings.Join(strings.Fields(strings.TrimPrefix(line, "#")), "")
		if strings.HasPrefix(directive, "syntax=") {
			return nil, errors.New("upstream syntax directive requires a separate frontend review")
		}
	}
	return body, lines.Err()
}

func (m *Manager) buildProposal(ctx context.Context, op *Op) (*contract.Proposal, error) {
	if op.Request.Recipe.Build == nil {
		return nil, errors.New("choose a pinned source archive before building")
	}
	if op.Request.Limits.DownloadMaxBytes != nil || op.Request.Limits.WritableMaxBytes != nil {
		return nil, errors.New("source builds cannot enforce a total download or writable-storage ceiling")
	}
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	src := *op.Request.Recipe.Build
	for _, d := range src.Destinations {
		if !buildDestination.MatchString(d) {
			return nil, errors.New("each build destination must be an explicit public hostname and port")
		}
	}
	var sourceReference, sourceCommit string
	if src.ArchiveDigest == "" {
		sourceReference = src.URL
		var err error
		sourceCommit, err = m.pinGitHubSource(ctx, op.ID, &src)
		if err != nil {
			return nil, err
		}
	}
	archive, err := m.saveSource(ctx, op, &src)
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(m.Paths.Staging, "build-prepare-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	if err := unpackSource(ctx, archive, src.ArchiveDigest, root); err != nil {
		return nil, err
	}
	if sourceCommit != "" {
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		if len(entries) != 1 || !entries[0].IsDir() || !strings.HasSuffix(entries[0].Name(), "-"+sourceCommit) {
			return nil, errors.New("the GitHub source archive has no matching commit root")
		}
		src.Subdirectory = filepath.Join(entries[0].Name(), src.Subdirectory)
	}
	dir, file, err := dockerfileContext(root, src)
	if err != nil {
		return nil, err
	}
	platform := "linux/" + m.Arch
	plan := &contract.BuildPlan{
		Strategy: "dockerfile", Source: src, Platform: platform, Worker: engine.BuildWorkerImage(m.Arch), Frontend: dockerfileFrontend(m.Arch),
		WorkerSnapshotter: packageWorkerSnapshotter, ContextDigest: src.ArchiveDigest, Images: []contract.BuildImage{}, SourceReference: sourceReference, SourceCommit: sourceCommit,
	}
	if plan.Worker == "" || plan.Frontend == "" {
		return nil, errors.New("the engine platform has no pinned source builder")
	}
	var derived []string
	body, err := inspectDockerfile(filepath.Join(dir, file))
	if op.Request.Strategy == "railpack" || op.Request.Strategy == "auto" && src.Dockerfile == "" && errors.Is(err, os.ErrNotExist) {
		derived, err = m.railpackPlan(ctx, op, archive, plan)
	} else if err == nil {
		plan.DefinitionDigest = contract.Digest(body)
	}
	if err != nil {
		return nil, err
	}
	for _, selector := range append(src.Bases, derived...) {
		ref, err := registry.Parse(selector)
		if err != nil {
			return nil, err
		}
		client, err := m.imageRegistry(ref)
		if err != nil {
			return nil, err
		}
		r, err := client.Resolve(ctx, ref, "linux", m.Arch)
		if err != nil {
			return nil, err
		}
		plan.Images = append(plan.Images, contract.BuildImage{Selector: canonicalImage(ref, false), Ref: canonicalImage(ref, true) + "@" + r.PlatformDigest})
	}
	limits := op.Request.Limits
	workerSeconds := int64(sourceWorkerTimeout(plan.Source) / time.Second)
	if seconds := limits.DurationMaxSeconds; seconds != nil && *seconds > 0 && *seconds < workerSeconds {
		workerSeconds = *seconds
	}
	limits.DurationMaxSeconds = &workerSeconds
	zero := int64(0)
	return &contract.Proposal{
		SchemaVersion: contract.ProposalV2, Phase: "build", Build: plan, Revision: 1, RequestID: op.Request.RequestID,
		Limits: limits, Estimates: contract.Estimates{Currency: op.Request.Limits.Currency, InstallerCostMicros: &zero},
	}, nil
}

func canonicalImage(ref registry.Ref, nameOnly bool) string {
	name := ref.Registry + "/" + ref.Repo
	if ref.Registry == "registry-1.docker.io" {
		name = "docker.io/" + ref.Repo
	}
	if nameOnly {
		return name
	}
	if ref.Digest != "" {
		return name + "@" + ref.Digest
	}
	return name + ":" + ref.Tag
}
