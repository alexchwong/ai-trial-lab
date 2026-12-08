package atl

// Lifecycle of the fixed foundational infrastructure (spec v1.1 §3.5): Quit
// stops the consumer before its provider (ordinary installer, then its
// search relay, then the search service) and verifies the result; relaunch
// resumes only components that already exist, from approved and verified
// artifacts, without new downloads or approvals.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// infraParts are the foundational runtime objects, consumers first, with the
// ATL ownership labels each must carry.
func infraParts() []struct{ name, app, role string } {
	return []struct{ name, app, role string }{
		{installer.InstanceFor(installer.Installer).Container + "_config", installer.Installer, installer.OfflineConfigRole},
		{installer.InstanceFor(installer.Installer).Container, installer.Installer, "openclaw"},
		{sandbox.ContainerName(installer.Installer, sandbox.SearchLinkRole+"_"+installer.SearchSubject), installer.Installer, sandbox.SearchLinkRole},
		{sandbox.ContainerName(installer.Installer, "egress"), installer.Installer, "egress"},
		{installer.SearchContainer(), installer.SearchSubject, "searxng"},
		{sandbox.ContainerName(installer.SearchSubject, "egress"), installer.SearchSubject, "egress"},
	}
}

// observeInfra returns the IDs of ATL-owned foundational containers by name.
// Same-name containers without ATL's labels are never included.
func (l *Lab) observeInfra(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	var issues []error
	for _, p := range infraParts() {
		c, err := l.Eng.ContainerState(ctx, p.name)
		if err != nil {
			if !errors.Is(err, engine.ErrNotFound) {
				issues = append(issues, fmt.Errorf("inspect %s: %w", p.name, err))
			}
			continue
		}
		if c.Labels[engine.LabelManaged] != "true" || c.Labels[engine.LabelApp] != p.app || c.Labels[engine.LabelRole] != p.role {
			continue
		}
		if p.role == installer.OfflineConfigRole && !l.verifiedOfflineWorker(*c) {
			continue
		}
		out[p.name] = c.ID
	}
	return out, errors.Join(issues...)
}

// verifiedOfflineWorker bounds crash cleanup to ATL's pinned, isolated
// worker with the exact installer volume and optional read-only plugin stage.
func (l *Lab) verifiedOfflineWorker(c engine.Container) bool {
	if c.NetworkMode != "none" || (len(c.Networks) != 0 && (len(c.Networks) != 1 || c.Networks[0] != "none")) {
		return false
	}
	if !l.pinnedOpenClawImage(c.ImageRef) {
		return false
	}
	inst := installer.InstanceFor(installer.Installer)
	want := engine.Expect{Volumes: []engine.VolumeMount{{Name: inst.Volume, Target: l.OC.Lock.StateTarget}}}
	for _, mount := range c.Mounts {
		if mount.Type == "bind" && mount.Destination == l.OC.Infra.SearchPlugin.StageTarget {
			want.Binds = []engine.Bind{{Source: l.pluginStage(), Target: mount.Destination, ReadOnly: true}}
		}
	}
	return len(engine.Verify(c, want)) == 0
}

func (l *Lab) pinnedOpenClawImage(image string) bool {
	for _, digest := range l.OC.Lock.Image.Digests {
		if digest != nil && image == l.OC.Lock.Image.Repository+"@"+*digest {
			return true
		}
	}
	return false
}

// stopOwned stops (never removes) ATL-owned stateful containers and removes
// stateless helpers (relay, egress). only, when set, limits it to those IDs.
func (l *Lab) stopOwned(ctx context.Context, only map[string]bool) error {
	current, observeErr := l.observeInfra(ctx)
	if observeErr != nil {
		return observeErr
	}
	var targets []struct{ name, app, role string }
	for _, p := range infraParts() {
		id, ok := current[p.name]
		if !ok || (only != nil && !only[id]) {
			continue
		}
		targets = append(targets, p)
	}
	providers := make([][]int, len(targets))
	for consumer, c := range targets {
		for provider, p := range targets {
			switch {
			case c.role == "openclaw" && (p.role == sandbox.SearchLinkRole || p.role == "egress" && p.app == c.app):
				providers[consumer] = append(providers[consumer], provider)
			case c.role == sandbox.SearchLinkRole && p.role == "searxng":
				providers[consumer] = append(providers[consumer], provider)
			case c.role == "searxng" && p.role == "egress" && p.app == c.app:
				providers[consumer] = append(providers[consumer], provider)
			}
		}
	}
	outcomes := stopInDependencyOrder(ctx, providers, func(ctx context.Context, target int) error {
		p := targets[target]
		id := current[p.name]
		if _, err := l.Eng.StopAndObserve(ctx, id); err != nil {
			return fmt.Errorf("stop %s: %w", p.name, err)
		}
		if p.role == sandbox.SearchLinkRole || p.role == "egress" || p.role == installer.OfflineConfigRole {
			if err := l.Eng.RemoveStopped(ctx, id); err != nil {
				return fmt.Errorf("remove %s: %w", p.name, err)
			}
		}
		return nil
	})
	var issues []error
	for i, outcome := range outcomes {
		if outcome != nil {
			issues = append(issues, fmt.Errorf("%s: %w", targets[i].name, outcome))
		}
	}
	return errors.Join(issues...)
}

type setupAttempt struct {
	ID     string            `json:"id"`
	Before map[string]string `json:"before"`
}

// beginAttempt records the identity that setup will put on each new
// container, along with the IDs that are already present.
func (l *Lab) beginAttempt(ctx context.Context) (setupAttempt, error) {
	before, err := l.observeInfra(ctx)
	if err != nil {
		return setupAttempt{}, err
	}
	attempt := setupAttempt{ID: store.NewID("bootstrap"), Before: before}
	b, _ := json.Marshal(attempt)
	return attempt, l.S.SetSetting("bootstrap.attempt", string(b), -1)
}

// endAttempt clears the journal; on failure it first stops or removes the
// components this attempt created (state volumes are kept).
func (l *Lab) endAttempt(attempt setupAttempt, failed bool) {
	if failed {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		created := map[string]bool{}
		observed, observeErr := l.observeInfra(ctx)
		var issues []error
		issues = append(issues, observeErr)
		for name, id := range observed {
			if attempt.Before[name] == id {
				continue
			}
			c, err := l.Eng.ContainerState(ctx, id)
			if err == nil && c.Labels[engine.LabelOperation] == attempt.ID {
				created[id] = true
			} else if err != nil && !errors.Is(err, engine.ErrNotFound) {
				issues = append(issues, err)
			}
		}
		if errors.Join(issues...) == nil {
			issues = append(issues, l.stopOwned(ctx, created))
		}
		if err := errors.Join(issues...); err != nil {
			l.S.Audit("supervisor", "bootstrap.cleanup_incomplete", "", map[string]string{"error": err.Error()})
			return // keep the journal so the next launch retries the cleanup
		}
		l.S.Audit("supervisor", "bootstrap.cleanup", fmt.Sprint(len(created)), nil)
	}
	_ = l.S.SetSetting("bootstrap.attempt", "", -1)
}

// recoverAttempt cleans up after a setup attempt interrupted by a crash.
func (l *Lab) recoverAttempt() {
	v, _, _ := l.S.GetSetting("bootstrap.attempt")
	if v == "" {
		return
	}
	var attempt setupAttempt
	if err := json.Unmarshal([]byte(v), &attempt); err != nil || attempt.ID == "" {
		// Older journals record only what existed before setup. They cannot
		// establish which new containers belonged to the interrupted attempt.
		l.S.Audit("supervisor", "bootstrap.cleanup_incomplete", "", map[string]string{"error": "legacy setup attempt has no recorded ownership identity"})
		return
	}
	l.endAttempt(attempt, true)
}

// shutdownInfraIDs checks observed runtime shapes and the recorded service
// identity before shutdown may touch any foundational container.
func (l *Lab) shutdownInfraIDs(ctx context.Context) (map[string]bool, error) {
	observed, observeErr := l.observeInfra(ctx)
	allowed := map[string]bool{}
	issues := []error{observeErr}
	record := l.bootRecord()
	for _, part := range infraParts() {
		id := observed[part.name]
		if id == "" {
			continue
		}
		c, err := l.Eng.ContainerState(ctx, id)
		if err == nil {
			switch part.role {
			case "openclaw":
				if !l.pinnedOpenClawImage(c.ImageRef) {
					err = errors.New("unrecognized OpenClaw image")
				} else {
					_, err = l.OC.ObserveImage(ctx, installer.InstanceFor(installer.Installer), c.ImageRef)
				}
			case "searxng":
				locked := false
				for platform := range l.OC.Infra.SearXNG.Digests {
					image, imageErr := l.OC.Search.Image(platform)
					if imageErr == nil && image == c.ImageRef {
						locked = true
						break
					}
				}
				if locked {
					_, err = l.OC.Search.Observe(ctx, c.ImageRef)
				} else {
					err = errors.New("unrecognized search service image")
				}
				if record != nil && record.SearchService != nil {
					network, networkErr := l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject))
					if c.ID != record.SearchService.ContainerID || networkErr != nil || network != record.SearchService.NetworkID {
						err = errors.New("search service differs from its recorded container or network")
					}
				}
			case "egress", sandbox.SearchLinkRole:
				image, _, imageErr := l.Eng.ImageInfo(ctx, l.HelperImage)
				networks := []string{sandbox.AppNetwork(part.app), sandbox.EgressNetwork}
				if part.role == sandbox.SearchLinkRole {
					networks[1] = sandbox.AppNetwork(installer.SearchSubject)
				}
				if imageErr != nil || image == "" || len(engine.Verify(*c, engine.Expect{ImageID: image, Networks: networks})) != 0 {
					err = errors.New("helper image or sandbox differs from its approved identity")
				} else {
					err = l.SB.VerifyRecordedHelper(ctx, c)
				}
			}
		}
		if err != nil {
			issues = append(issues, fmt.Errorf("%s was preserved: %w", part.name, err))
			continue
		}
		allowed[id] = true
	}
	return allowed, errors.Join(issues...)
}

// stopInfrastructure runs during Quit after workers have drained. It also
// covers a failed or interrupted first setup, which has no completion record.
func (l *Lab) stopInfrastructure() error {
	if !l.Probe().Reachable {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	unlock := l.Ops.LockInstaller()
	defer unlock()
	ids, identityErr := l.shutdownInfraIDs(ctx)
	if len(ids) == 0 && identityErr == nil {
		return nil
	}
	err := identityErr
	if err == nil {
		err = l.S.SetSetting("instance.installer.route", "", -1)
	}
	if err == nil {
		err = l.stopOwned(ctx, ids)
	}
	if err != nil {
		l.S.Audit("supervisor", "shutdown.infrastructure_unverified", "", map[string]string{"error": err.Error()})
		fmt.Fprintln(os.Stderr, "AI Trial Lab closed. Its installation assistant or search service could not be verified as stopped.")
		return err
	}
	l.S.Audit("supervisor", "shutdown.infrastructure_stopped", "", nil)
	return nil
}

// resumeInfrastructure restarts stopped approved components after launch.
// Missing components are not recreated here: setup review does that.
func (l *Lab) resumeInfrastructure() {
	l.recoverAttempt()
	rec := l.bootRecord()
	if rec == nil {
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, 5*time.Minute)
	defer cancel()
	inst := installer.InstanceFor(installer.Installer)
	c, err := l.OC.Observe(ctx, inst)
	if err != nil || c.Running {
		return // missing, foreign or already running: nothing to resume
	}
	var steps []string
	if l.OC.SearchImage != "" {
		if sc, err := l.Eng.ContainerState(ctx, installer.SearchContainer()); err == nil && !sc.Running {
			if err := l.OC.Search.Ensure(ctx, l.OC.SearchImage, "resume"); err != nil {
				l.S.Audit("supervisor", "resume.search_failed", "", map[string]string{"error": err.Error()})
			} else if err := l.recordServiceIdentity(ctx); err != nil {
				l.S.Audit("supervisor", "resume.search_identity_failed", "", map[string]string{"error": err.Error()})
			} else {
				steps = append(steps, "search service")
			}
		}
	}
	unlock := l.Ops.LockInstaller()
	err = l.OC.Ensure(ctx, inst, nil, "resume")
	_ = l.S.SetSetting("instance.installer.route", "", -1)
	unlock()
	if err != nil {
		l.S.Audit("supervisor", "resume.installer_failed", "", map[string]string{"error": err.Error()})
		return
	}
	steps = append(steps, "installation assistant")
	l.S.Audit("supervisor", "resume.infrastructure", strings.Join(steps, ", "), nil)
}

// recordServiceIdentity saves the observed identity of the approved search
// service after resume recreated it from the approved image and config.
func (l *Lab) recordServiceIdentity(ctx context.Context) error {
	rec := l.bootRecord()
	if rec == nil || rec.SearchService == nil {
		return nil
	}
	if err := l.OC.SearchServiceRunning(ctx); err != nil {
		return err
	}
	c, err := l.Eng.ContainerState(ctx, installer.SearchContainer())
	if err != nil {
		return err
	}
	netID, err := l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject))
	if err != nil {
		return err
	}
	rec.SearchService.ContainerID, rec.SearchService.NetworkID = c.ID, netID
	b, _ := json.Marshal(rec)
	return l.S.SetSetting("bootstrap", string(b), -1)
}
