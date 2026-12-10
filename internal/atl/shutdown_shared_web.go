package atl

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

type sharedWebLeavePlan struct {
	Action    string                 `json:"action,omitempty"`
	Targets   []store.ShutdownTarget `json:"targets,omitempty"`
	Consumers []string               `json:"consumers,omitempty"`
}

func (p sharedWebLeavePlan) digest() string {
	body, _ := json.Marshal(p)
	return contract.Digest(body)
}

func (l *Lab) previewSharedWebLeave(ctx context.Context) sharedWebLeavePlan {
	if !l.deterministicPackage() {
		return sharedWebLeavePlan{}
	}
	unverified := sharedWebLeavePlan{Action: "unverified"}
	plan, err := l.planShutdown(ctx, false)
	if err != nil {
		return unverified
	}
	running := map[string]*engine.Container{}
	for _, target := range plan.Targets {
		c, err := l.Eng.ContainerState(ctx, target.Identity)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil || c.Name != target.Name || c.ID != target.Identity {
			return unverified
		}
		if c.Running {
			running[target.ObjectID] = c
		}
	}
	byRole := map[string][]store.ShutdownTarget{}
	consumers := map[string]bool{}
	for _, target := range plan.Targets {
		c := running[target.ObjectID]
		if c == nil {
			continue
		}
		role, app := c.Labels[engine.LabelRole], c.Labels[engine.LabelApp]
		if app == webSpellOwner || app == installer.SearchSubject {
			byRole[role] = append(byRole[role], target)
			continue
		}
		if role != "app" && role != "openclaw" {
			continue
		}
		for _, provider := range target.Providers {
			link := running[provider]
			if link == nil || link.Labels[engine.LabelRole] != sandbox.SearchLinkRole ||
				link.Labels[engine.LabelProvider] != installer.SearchSubject || link.Labels[engine.LabelApp] != app {
				continue
			}
			if role == "openclaw" {
				consumers[app] = true
				continue
			}
			grants, err := l.Reg.Grants(app, "", "committed")
			if err != nil {
				return unverified
			}
			for _, g := range grants {
				if g.ResourceID == resources.SharedSearch && g.Mode == "connect" && g.Scope == "runtime" {
					consumers[app] = true
				}
			}
		}
	}
	var result sharedWebLeavePlan
	for _, role := range []string{"shared-publish", "webspell", sandbox.SearchLinkRole, "searxng", "egress"} {
		targets := byRole[role]
		slices.SortFunc(targets, func(a, b store.ShutdownTarget) int { return strings.Compare(a.Name, b.Name) })
		for _, target := range targets {
			target.Providers = nil
			result.Targets = append(result.Targets, target)
		}
	}
	if len(result.Targets) == 0 {
		return result
	}
	for app := range consumers {
		result.Consumers = append(result.Consumers, app)
	}
	slices.Sort(result.Consumers)
	result.Action = "stop"
	if len(result.Consumers) > 0 {
		result.Action = "retain"
	}
	return result
}

func (l *Lab) stopSharedWebOnLeave(ctx context.Context, approved sharedWebLeavePlan) error {
	if approved.Action != "stop" {
		return nil
	}
	if current := l.previewSharedWebLeave(ctx); current.digest() != approved.digest() {
		return errors.New("the shared web service plan changed before shutdown")
	}
	for _, target := range approved.Targets {
		key := "shutdown.leave.shared:" + target.Identity
		intent, _ := json.Marshal(map[string]string{"state": "intent", "name": target.Name, "preview": approved.digest()})
		if err := l.S.SetSetting(key, string(intent), -1); err != nil {
			return err
		}
		result, err := l.Eng.StopAndObserve(ctx, target.Identity)
		if err != nil {
			return err
		}
		body, _ := json.Marshal(result)
		if err := l.S.SetSetting(key, string(body), -1); err != nil {
			return err
		}
	}
	return nil
}
