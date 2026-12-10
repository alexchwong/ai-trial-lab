package atl

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

func (l *Lab) planShutdown(ctx context.Context, quit bool) (store.ShutdownPlan, error) {
	claim, err := ownership.VerifyEstablished(ctx, l.Eng, l.S)
	if err != nil {
		return store.ShutdownPlan{}, err
	}
	plan := store.ShutdownPlan{Lab: claim.LabID, Engine: claim.EngineID, Quit: quit}
	objects, err := l.S.OwnedObjects(claim.LabID)
	if err != nil {
		return plan, err
	}
	rows, err := l.S.DB.Query("SELECT id,runtime_json,prior_runtime_json FROM app WHERE management_kind='managed'")
	if err != nil {
		return plan, err
	}
	byContainer := map[string]ops.Runtime{}
	for _, row := range rows {
		for _, column := range []string{"runtime_json", "prior_runtime_json"} {
			if raw := row.Str(column); raw != "" && raw != "null" {
				var runtime ops.Runtime
				if err := json.Unmarshal([]byte(raw), &runtime); err != nil {
					return plan, err
				}
				byContainer[runtime.ContainerID] = runtime
			}
		}
	}
	type targetInfo struct{ app, role, provider string }
	var observed []targetInfo
	for _, o := range objects {
		if o.Kind != "container" || o.State == "absent" || o.Provenance == "borrowed" {
			continue
		}
		if o.EngineID != plan.Engine || o.State != "present" || o.Identity == "" || o.Locator == "" {
			return plan, store.ErrOwnershipChanged
		}
		info := targetInfo{app: o.OwnerID}
		c, err := l.Eng.ContainerState(ctx, o.Identity)
		if err == nil {
			if c.ID != o.Identity || c.Name != o.Locator || c.Labels[engine.LabelManaged] != "true" {
				return plan, store.ErrOwnershipChanged
			}
			info = targetInfo{app: c.Labels[engine.LabelApp], role: c.Labels[engine.LabelRole], provider: c.Labels[engine.LabelProvider]}
			if info.app == "" || info.role == "" || o.Creation != c.Labels[engine.LabelOperation] &&
				o.Creation != c.Labels[engine.LabelCreated] && o.Creation != c.Labels[engine.LabelStep] {
				return plan, store.ErrOwnershipChanged
			}
		} else if !errors.Is(err, engine.ErrNotFound) {
			return plan, err
		}
		target := store.ShutdownTarget{ObjectID: o.ID, Identity: o.Identity, Name: o.Locator}
		if info.role == "app" || o.Scope == "app" && info.role == "" {
			row, err := l.S.DB.QueryRow("SELECT id FROM operation WHERE state='interrupted' AND app_id=?", info.app)
			if err != nil && !errors.Is(err, sqlite.ErrNoRows) {
				return plan, err
			}
			target.InterruptedOp = row.Str("id")
		}
		observed = append(observed, info)
		plan.Targets = append(plan.Targets, target)
	}
	for i, consumer := range observed {
		for j, provider := range observed {
			if i == j {
				continue
			}
			uses := false
			switch consumer.role {
			case "display", "research", "publish":
				uses = consumer.app == provider.app && provider.role == "app"
			case "shared-publish":
				uses = consumer.app == provider.app && (provider.role == "webspell" || provider.role == "searxng")
			case "openclaw", "app", "searxng", "webspell":
				uses = consumer.app == provider.app && (provider.role == "egress" || provider.role == "link" || provider.role == sandbox.SearchLinkRole)
			case sandbox.SearchLinkRole:
				uses = provider.app == installer.SearchSubject && provider.role == "searxng"
			case "link":
				uses = consumer.provider == provider.app && provider.role == "app"
			}
			if provider.role == "app" {
				rt := byContainer[plan.Targets[i].Identity]
				for _, link := range rt.Links {
					uses = uses || link.Provider == provider.app
				}
				for _, route := range rt.Allow {
					uses = uses || route.Internal && strings.TrimPrefix(route.Network, "atl_app_") == provider.app
				}
			}
			if uses {
				plan.Targets[i].Providers = append(plan.Targets[i].Providers, plan.Targets[j].ObjectID)
			}
		}
	}
	return plan, l.verifyShutdownInventory(ctx, plan, false)
}
