package atl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/fetch"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/models"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/release"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/transfer"
)

// apiError is the stable error body for rejected mutations.
type apiError struct {
	Code        string `json:"code"`
	Reason      string `json:"reason"`
	ReasonCode  string `json:"reason_code,omitempty"`
	Retryable   bool   `json:"retryable"`
	OperationID string `json:"operation_id,omitempty"`
	// ActivityID identifies the existing in-progress action a conflict
	// refers to, when the requesting session can see it.
	ActivityID string `json:"activity_id,omitempty"`
	HTTP       int    `json:"-"`
}

func (e *apiError) Error() string { return e.Code + ": " + e.Reason }

func writeAPIErr(w http.ResponseWriter, e *apiError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.HTTP)
	e.Reason = redact.String(e.Reason)
	_ = json.NewEncoder(w).Encode(e)
}

// fail maps any error to the stable error body and status code.
func fail(w http.ResponseWriter, err error) {
	var oe *ops.Error
	var ae *apiError
	var ve *contract.ValidationError
	switch {
	case errors.As(err, &oe):
		writeAPIErr(w, &apiError{Code: oe.Code, Reason: oe.Reason, Retryable: oe.Retryable, OperationID: oe.OperationID, HTTP: oe.HTTP})
	case errors.As(err, &ae):
		writeAPIErr(w, ae)
	case errors.As(err, &ve):
		writeAPIErr(w, &apiError{Code: "invalid", Reason: ve.Error(), HTTP: 400})
	case errors.Is(err, resources.ErrNotFound), errors.Is(err, routes.ErrNotFound):
		writeAPIErr(w, &apiError{Code: "not_found", Reason: err.Error(), HTTP: 404})
	case errors.Is(err, resources.ErrPolicy), errors.Is(err, routes.ErrBlocked), errors.Is(err, routes.ErrUncapped), errors.Is(err, fetch.ErrDestination):
		writeAPIErr(w, &apiError{Code: "policy_denied", Reason: err.Error(), HTTP: 403})
	case errors.Is(err, resources.ErrPath):
		writeAPIErr(w, &apiError{Code: "path_refused", Reason: err.Error(), HTTP: 400})
	case errors.Is(err, transfer.ErrChanged), errors.Is(err, transfer.ErrInvalid), errors.Is(err, store.ErrStale):
		writeAPIErr(w, &apiError{Code: "conflict", Reason: err.Error(), Retryable: true, HTTP: 409})
	default:
		writeAPIErr(w, &apiError{Code: "error", Reason: err.Error(), Retryable: true, HTTP: 500})
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &apiError{Code: "malformed", Reason: err.Error(), HTTP: 400}
	}
	return nil
}

func (l *Lab) routes(mux *http.ServeMux) {
	h := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			v, err := fn(w, r)
			if err != nil {
				fail(w, err)
				return
			}
			if v != nil {
				writeJSON(w, v)
			}
		})
	}
	const p = "/api/v1"
	l.researchRoutes(h)
	mux.HandleFunc("POST "+p+"/quit", l.quit)
	if l.safetyStore {
		l.shutdownRoutes(mux)
		l.labMaintenanceRoutes(mux)
	}
	h("GET "+release.ManagementSessionPath, func(w http.ResponseWriter, r *http.Request) (any, error) {
		s, _ := l.sessionFor(r)
		return map[string]any{"csrf": s.csrf, "version": Version, "source_sha": SourceSHA, "platform": Platform(), "wsl": os.Getenv("WSL_DISTRO_NAME") != "",
			"lifecycle_safety": l.safetyStore}, nil
	})

	// --- first launch and OpenClaw bootstrap ---
	h("GET "+p+"/activity", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.activityView(r) })
	h("GET "+p+"/bootstrap", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.BootStatus(), nil })
	h("GET "+p+"/webspell", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.sharedWebStatus(r.Context()), nil })
	h("GET "+release.WindowsSharedWebPath, func(w http.ResponseWriter, r *http.Request) (any, error) {
		session, _ := l.sessionFor(r)
		if !session.probe || !strings.HasPrefix(l.buildIdentity.Target, "windows-") {
			return nil, &apiError{Code: "probe_required", HTTP: 403, Reason: "Use the Windows launcher."}
		}
		return l.sharedWebEndpoints(r.Context())
	})
	h("POST "+release.WindowsSharedWebPath, func(w http.ResponseWriter, r *http.Request) (any, error) {
		session, _ := l.sessionFor(r)
		if !session.probe || !strings.HasPrefix(l.buildIdentity.Target, "windows-") {
			return nil, &apiError{Code: "probe_required", HTTP: 403, Reason: "Use the Windows launcher."}
		}
		var body struct {
			Digest string `json:"digest"`
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		pair, err := l.sharedWebEndpoints(r.Context())
		if err != nil {
			return nil, err
		}
		if body.Digest != pair.Digest {
			return nil, &apiError{Code: "stale_endpoints", HTTP: 409, Reason: "The shared endpoints changed."}
		}
		l.mu.Lock()
		l.sharedWindowsDigest = pair.Digest
		l.mu.Unlock()
		return map[string]bool{"verified": true}, nil
	})
	h("POST "+p+"/webspell/approve", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Digest string `json:"digest"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if err := l.admitSharedWeb(r.Context(), b.Digest, true); err != nil {
			return nil, err
		}
		return map[string]string{"state": "starting"}, nil
	})
	h("POST "+p+"/webspell/decline", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Digest string `json:"digest"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if err := l.declineSharedWeb(r.Context(), b.Digest); err != nil {
			return nil, err
		}
		return map[string]string{"state": "declined"}, nil
	})
	h("POST "+p+"/bootstrap/plan", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.PlanBootstrap(r.Context()) })
	h("POST "+p+"/bootstrap/approve", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if l.deterministicPackage() {
			return nil, &apiError{Code: "installer_retired", Reason: "Use the shared web service setup or prepare an app installation.", HTTP: 409}
		}
		var b struct {
			Digest                 string `json:"digest"`
			PlanDigest             string `json:"plan_digest"`
			AcknowledgeUnqualified bool   `json:"acknowledge_unqualified"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		// Admit first, then report the state the admission produced (never
		// the pre-admission plan).
		if err := l.ApproveBootstrap(b.Digest, b.PlanDigest, b.AcknowledgeUnqualified); err != nil {
			return nil, err
		}
		return l.BootStatus(), nil
	})

	// --- operations (spec §4 API) ---
	h("POST "+p+"/operations", func(w http.ResponseWriter, r *http.Request) (any, error) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return nil, err
		}
		var choice struct {
			CatalogueID string `json:"catalogue_id"`
		}
		_ = json.Unmarshal(body, &choice)
		var entry *catalogue.Entry
		if choice.CatalogueID != "" {
			entry, _ = l.selectedShopEntry(r, choice.CatalogueID)
		}
		op, created, err := l.Ops.CreateWithCatalogue(r.Header.Get("Idempotency-Key"), body, entry)
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "application/json")
		if created {
			w.WriteHeader(http.StatusAccepted)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": op.ID, "state": op.State, "app_id": op.AppID})
		return nil, nil
	})
	h("GET "+p+"/operations", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Ops.List(r.URL.Query().Get("app"), 50)
	})
	h("GET "+p+"/operations/{id}", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.operationView(r.PathValue("id")) })
	h("POST "+p+"/operations/{id}/messages", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Body   string `json:"body"`
			Revise bool   `json:"revise"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if _, err := l.Ops.Message(r.PathValue("id"), b.Body, b.Revise); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	h("POST "+p+"/operations/{id}/approve", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b ops.ApproveBody
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if _, err := l.Ops.Approve(r.PathValue("id"), b); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	h("POST "+p+"/operations/{id}/reject", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if _, err := l.Ops.Reject(r.PathValue("id")); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	h("POST "+p+"/operations/{id}/cancel", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if _, err := l.Ops.Cancel(r.PathValue("id")); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	// Amendment §3: private context is never released to a cloud installer.
	h("POST "+p+"/operations/{id}/release", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return nil, &apiError{Code: "unsupported_action", Reason: "private content is never released to a cloud installer; private planning uses the local private installer", HTTP: 422}
	})
	h("POST "+p+"/operations/{id}/observe", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b ops.ObserveBody
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if _, err := l.Ops.Observe(r.PathValue("id"), b); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	h("POST "+p+"/operations/{id}/resume", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if _, err := l.Ops.Resume(r.PathValue("id")); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	h("POST "+p+"/operations/{id}/cleanup", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if _, err := l.Ops.Cleanup(r.Context(), r.PathValue("id")); err != nil {
			return nil, err
		}
		return l.operationView(r.PathValue("id"))
	})
	h("POST "+p+"/operations/{id}/retry", func(w http.ResponseWriter, r *http.Request) (any, error) {
		op, err := l.Ops.Retry(r.PathValue("id"), r.Header.Get("Idempotency-Key"))
		if err != nil {
			return nil, err
		}
		return l.operationView(op.ID)
	})
	h("GET "+p+"/operations/{id}/proposal/{rev}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var rev int
		fmt.Sscan(r.PathValue("rev"), &rev)
		b, d, st, err := l.Ops.Proposal(r.PathValue("id"), rev)
		if err != nil {
			return nil, err
		}
		return map[string]any{"revision": rev, "digest": d, "status": st, "proposal": json.RawMessage(b)}, nil
	})

	// --- apps ---
	h("GET "+p+"/apps", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.appsView() })
	h("POST "+p+"/apps/{id}/lifecycle", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Action string `json:"action"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		op, err := l.Ops.Lifecycle(r.PathValue("id"), b.Action, r.Header.Get("Idempotency-Key"))
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": op.ID, "state": op.State})
		return nil, nil
	})
	h("POST "+p+"/apps/register", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b ops.RegisterBody
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		id, err := l.Ops.Register(b)
		return map[string]any{"app_id": id}, err
	})
	h("POST "+p+"/apps/{id}/launch", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		return l.track(r, actSpec{Kind: "open", Subject: id, Label: "Open an app", Stage: "opening", Page: "apps", Key: "open:" + id, SafeReason: true},
			func(ctx context.Context) (any, error) { return l.launch(ctx, r, id) })
	})
	// Runs a CLI app's verified launch argv in its running runtime (bounded).
	h("POST "+p+"/apps/{id}/run", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		return l.track(r, actSpec{Kind: "cli_run", Subject: id, Label: "Run an app's verified command", Stage: "running the verified command", Page: "apps", Key: "cli:" + id},
			func(ctx context.Context) (any, error) {
				out, code, trunc, err := l.Ops.RunLaunch(ctx, id)
				if err != nil {
					return nil, err
				}
				if code != 0 {
					// A completed command with a nonzero exit is a failed run,
					// not a successful action; the response is unchanged.
					settleAs(ctx, "failed", fmt.Sprintf("exited with status %d", code))
				}
				return map[string]any{"exit": code, "output": redact.String(out), "truncated": trunc}, nil
			})
	})
	// Managed lifecycle (amendment §2): single-use previews bound to the
	// inventory digest; confirmation admits the mutation and consumes the
	// preview in one transaction.
	h("POST "+p+"/apps/{id}/lifecycle/preview", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Action string `json:"action"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.Ops.PreviewLifecycle(r.Context(), r.PathValue("id"), b.Action)
	})
	h("POST "+p+"/lifecycle/previews/{pid}/confirm", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Digest string `json:"digest"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		op, err := l.Ops.ConfirmLifecycle(r.Context(), r.PathValue("pid"), b.Digest, r.Header.Get("Idempotency-Key"))
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": op.ID, "state": op.State})
		return nil, nil
	})
	h("POST "+p+"/lifecycle/previews/{pid}/cancel", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]any{"cancelled": r.PathValue("pid")}, l.Ops.CancelPreview(r.PathValue("pid"))
	})
	h("POST "+p+"/apps/{id}/retry-cleanup", func(w http.ResponseWriter, r *http.Request) (any, error) {
		op, pv, err := l.Ops.RetryCleanup(r.Context(), r.PathValue("id"), r.Header.Get("Idempotency-Key"))
		if err != nil {
			return nil, err
		}
		if pv != nil {
			return map[string]any{"preview": pv, "note": "Permanent deletion remains: confirm this fresh preview."}, nil
		}
		return map[string]any{"operation_id": op.ID, "state": op.State}, nil
	})
	h("GET "+p+"/apps/{id}/lifecycle", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		out := map[string]any{"cleanup": l.Ops.CleanupState(id)}
		if rec := l.Ops.ReinstallRecordOf(id); rec != nil {
			out["reinstall_record"] = map[string]any{"image_ref": rec.ImageRef, "image_id": rec.ImageID, "version": rec.ObservedVersion,
				"volumes": rec.Volumes, "grants": len(rec.Grants), "verified_operation": rec.VerifiedOperation, "private": rec.Private}
		}
		return out, nil
	})
	// Compatibility: the earlier retained-data deletion endpoints.
	h("POST "+p+"/apps/{id}/delete-data/preview", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Ops.PreviewLifecycle(r.Context(), r.PathValue("id"), ops.ActDeleteData)
	})
	h("POST "+p+"/apps/{id}/delete-data/confirm", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			PreviewID string `json:"preview_id"`
			Digest    string `json:"digest"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		key := r.Header.Get("Idempotency-Key")
		if key == "" {
			key = "delete-data-" + b.PreviewID
		}
		op, err := l.Ops.ConfirmLifecycle(r.Context(), b.PreviewID, b.Digest, key)
		if err != nil {
			return nil, err
		}
		return map[string]any{"operation_id": op.ID, "state": op.State}, nil
	})
	// Amendment §4: the generic chat action was removed; stale clients get
	// an explicit unsupported-action response.
	for _, path := range []string{"GET " + p + "/apps/{id}/private/capabilities", "POST " + p + "/apps/{id}/private/chat"} {
		h(path, func(w http.ResponseWriter, r *http.Request) (any, error) {
			return nil, &apiError{Code: "unsupported_action", Reason: "the generic private chat was removed; open the app's own interface with Open", HTTP: 422}
		})
	}
	// Private display (amendment §4).
	h("GET "+p+"/display", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]any{"status": l.DisplayStatus(r.Context()), "instances": l.DisplayInstances()}, nil
	})
	h("POST "+p+"/display/plan", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.track(r, actSpec{Kind: "display_download", Label: "Prepare the display browser download", Stage: "preparing download details", Page: "settings", Key: "display", SafeReason: true},
			func(ctx context.Context) (any, error) { return l.PlanDisplay(ctx) })
	})
	h("POST "+p+"/display/approve", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Digest                 string `json:"digest"`
			PlanDigest             string `json:"plan_digest"`
			AcknowledgeUnqualified bool   `json:"acknowledge_unqualified"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.track(r, actSpec{Kind: "display_download", Label: "Download the display browser", Stage: "checking the approved digest", Page: "settings", Key: "display", SafeReason: true},
			func(ctx context.Context) (any, error) {
				return l.ApproveDisplay(ctx, b.Digest, b.AcknowledgeUnqualified)
			})
	})
	h("POST "+p+"/apps/{id}/display/close", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := l.CloseDisplays(r.PathValue("id")); err != nil {
			return nil, &apiError{Code: "stop_outcome_unknown", Reason: "Display access was revoked. The browser stop remains unconfirmed and its profile was preserved.", HTTP: 409, Retryable: true}
		}
		return map[string]any{"closed": true}, nil
	})
	h("POST "+p+"/session/end", func(w http.ResponseWriter, r *http.Request) (any, error) {
		if id, ok := l.sessionID(r); ok {
			l.endSession(id)
		}
		return map[string]any{"ended": true}, nil
	})
	h("POST "+p+"/personal/configure", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			RouteID       string `json:"route_id"`
			ApproveCreate bool   `json:"approve_create"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		label := "Start the personal assistant"
		if b.ApproveCreate {
			label = "Create the personal assistant"
		}
		return l.track(r, actSpec{Kind: "personal", Label: label, Stage: "checking the provider", Page: "apps", Key: "personal", SafeReason: true},
			func(ctx context.Context) (any, error) {
				u, err := l.ConfigurePersonal(ctx, b.RouteID, b.ApproveCreate)
				if err != nil {
					return nil, err
				}
				return map[string]any{"url": u}, nil
			})
	})
	h("GET "+p+"/personal", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.PersonalStatus(r.Context()), nil })

	// --- resources, folders, models ---
	h("GET "+p+"/resources", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Reg.List(r.URL.Query().Get("kind"))
	})
	h("POST "+p+"/resources/folders", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Label       string `json:"label"`
			Path        string `json:"path"`
			Sensitivity string `json:"sensitivity"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		if b.Path == "" {
			b.Path = filepath.Join(l.Paths.Folders, safeName(b.Label))
			if err := os.MkdirAll(b.Path, 0o755); err != nil {
				return nil, err
			}
		}
		return l.Reg.RegisterFolder(b.Label, b.Path, b.Sensitivity, "owner")
	})
	h("DELETE "+p+"/resources/{id}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return map[string]any{"removed": r.PathValue("id")}, l.Reg.Remove(r.PathValue("id"))
	})
	h("GET "+p+"/grants", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Reg.Grants(r.URL.Query().Get("subject"), r.URL.Query().Get("operation"), "proposed", "provisional", "committed")
	})
	h("POST "+p+"/grants/{id}/revoke", func(w http.ResponseWriter, r *http.Request) (any, error) {
		g, err := l.Reg.RevokeGrant(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		result := map[string]any{"revoked": g.ID}
		if g.ResourceID == resources.SharedSearch && g.State == "committed" {
			if err := l.SB.RevokeAuxiliaryRole(r.Context(), g.Subject, sandbox.SearchLinkRole); err != nil {
				result["relay_state"] = "unverified"
			}
		}
		// Policy change: stop affected workloads and reconcile actual access.
		if g.State == "committed" {
			stopping, err := l.Ops.Lifecycle(g.Subject, "stop", "grant-revoke-"+g.ID+"-"+fmt.Sprint(time.Now().UnixNano()))
			if err != nil {
				l.S.Audit("supervisor", "grant.stop_admission_unverified", g.ID, map[string]string{"app": g.Subject})
				result["stop_state"] = "unverified"
			} else {
				result["stop_operation_id"], result["stop_state"] = stopping.ID, stopping.State
			}
		}
		return result, nil
	})
	h("GET "+p+"/workspace", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.workspace(r.Context()) })
	h("POST "+p+"/models/import-preview", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Path string `json:"path"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.Models.PreviewImport(b.Path, false)
	})
	h("POST "+p+"/models/import", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Path string `json:"path"`
			Copy bool   `json:"copy"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		e, err := l.Models.Import(r.Context(), b.Path, models.ImportOptions{Copy: b.Copy, Provenance: "selected by the owner"})
		if err == nil {
			res, err := l.Reg.RegisterModel(filepath.Base(e.Path), e.Path, e.Digest, e.SizeBytes)
			return map[string]any{"model": e, "resource": res, "format": "gguf"}, err
		}
		if !strings.Contains(err.Error(), "not a GGUF file") {
			return nil, err
		}
		// Any other format is registered as an opaque, read-only model file.
		real, digest, size, err := hashRegularFile(b.Path)
		if err != nil {
			return nil, &apiError{Code: "malformed", Reason: err.Error(), HTTP: 400}
		}
		res, err := l.Reg.RegisterModel(filepath.Base(real), real, digest, size)
		return map[string]any{"resource": res, "format": "opaque", "note": "format metadata not read; granted read-only like any model file"}, err
	})
	h("GET "+p+"/models", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.Models.List() })

	// --- transfers ---
	h("POST "+p+"/transfers/preview", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Source string   `json:"source_resource"`
			Dest   string   `json:"dest_resource"`
			Files  []string `json:"files"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.Transfers.NewPreview(b.Source, b.Dest, b.Files)
	})
	h("POST "+p+"/transfers/{id}/confirm", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Digest string `json:"digest"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		pid := r.PathValue("id")
		return l.track(r, actSpec{Kind: "transfer", Subject: pid, Label: "Copy reviewed files", Stage: "checking the reviewed files", Page: "workspace", Key: "transfer:" + pid, SafeReason: true},
			func(ctx context.Context) (any, error) {
				return l.Transfers.ConfirmWith(pid, b.Digest, func(st string, committed, total int) {
					stage(ctx, st)
					t := total
					units(ctx, committed, &t, "files")
				})
			})
	})
	h("GET "+p+"/folders/{id}/files", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.folderFiles(r.PathValue("id")) })

	// --- routes and settings ---
	h("GET "+p+"/routes", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.Routes.List() })
	h("POST "+p+"/routes", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Kind, Label, Model, Endpoint string
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.Routes.Create(b.Kind, b.Label, b.Model, b.Endpoint)
	})
	h("POST "+p+"/routes/{id}/key", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Key string `json:"key"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		rt, err := l.Routes.Get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if rt.Kind != routes.OpenRouter || strings.TrimSpace(b.Key) == "" {
			return nil, &apiError{Code: "malformed", Reason: "only OpenRouter routes take a key", HTTP: 400}
		}
		// The key itself never enters progress state.
		return l.track(r, actSpec{Kind: "route_key", Subject: rt.ID, Label: "Store the OpenRouter key", Stage: "reading the provider-enforced spending cap", Page: "settings", Key: "route:" + rt.ID},
			func(ctx context.Context) (any, error) {
				c, err := l.Routes.CheckOpenRouterKey(ctx, strings.TrimSpace(b.Key))
				if err != nil {
					return nil, &apiError{Code: "key_check_failed", Reason: err.Error(), HTTP: 403}
				}
				if !c.Verified {
					return nil, &apiError{Code: "uncapped", Reason: routes.ErrUncapped.Error(), HTTP: 403}
				}
				stage(ctx, "waiting for the installation assistant before replacing its key")
				unlock := l.Ops.LockInstaller()
				defer unlock()
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				current, err := l.Routes.Get(rt.ID)
				if err != nil {
					return nil, err
				}
				if current.Enabled != rt.Enabled || current.SecretName != rt.SecretName {
					return nil, &apiError{Code: "route_changed", Reason: "The route changed while this key was being checked. Review the route and try again.", HTTP: 409}
				}
				stage(ctx, "storing the key")
				if err := l.Secrets.Set(rt.SecretName, strings.TrimSpace(b.Key)); err != nil {
					return nil, err
				}
				if _, err := l.Reg.RegisterCredential(rt.ID, rt.SecretName); err != nil {
					return nil, err
				}
				return l.Routes.SetCap(rt.ID, c)
			})
	})
	h("POST "+p+"/routes/{id}/check", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		return l.track(r, actSpec{Kind: "route_check", Subject: id, Label: "Check a provider connection", Stage: "checking the provider", Page: "settings", Key: "route:" + id, SafeReason: true},
			func(ctx context.Context) (any, error) { return l.CheckRoute(ctx, id) })
	})
	// Sign-in stays pending until the login command ends; its owner
	// instructions are offered meanwhile through sign-in/status (initiating
	// session only), never through the activity feed.
	h("POST "+p+"/routes/{id}/sign-in", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		sid, _ := l.sessionID(r)
		return l.track(r, actSpec{Kind: "route_sign_in", Subject: id, Label: "Sign in to a provider", Stage: "waiting for the shared installation assistant", Page: "settings", Key: "route:" + id},
			func(ctx context.Context) (any, error) {
				out, err := l.signInLive(ctx, sid, id)
				return map[string]any{"output": out}, err
			})
	})
	h("GET "+p+"/routes/{id}/sign-in/status", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.signInStatus(r, r.PathValue("id"))
	})
	h("POST "+p+"/routes/{id}/sign-out", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		return l.track(r, actSpec{Kind: "route_sign_out", Subject: id, Label: "Sign out of a provider", Stage: "waiting for the shared installation assistant", Page: "settings", Key: "route:" + id, SafeReason: true},
			func(ctx context.Context) (any, error) {
				out, err := l.SignIn(ctx, id, true)
				return map[string]any{"output": out}, err
			})
	})
	h("POST "+p+"/routes/{id}/enable", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.Routes.Enable(r.PathValue("id"), true)
	})
	h("POST "+p+"/routes/{id}/disable", func(w http.ResponseWriter, r *http.Request) (any, error) {
		// Turning a provider off is never blocked by another action on it.
		id := r.PathValue("id")
		return l.track(r, actSpec{Kind: "route_disable", Subject: id, Label: "Turn off a provider", Stage: "blocking model work on this provider", Page: "settings", SafeReason: true},
			func(ctx context.Context) (any, error) { return l.DisableRoute(ctx, id) })
	})
	h("POST "+p+"/routes/{id}/consumers", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b struct {
			Consumer string `json:"consumer"`
			Approve  bool   `json:"approve"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		rt, err := l.Routes.Approve(r.PathValue("id"), b.Consumer, b.Approve)
		if err == nil && b.Approve && rt.Kind == routes.OpenRouter && b.Consumer != "installer" && b.Consumer != "personal" {
			_, err = l.Reg.RegisterCredential(rt.ID, rt.SecretName)
		}
		return rt, err
	})
	h("GET "+p+"/settings", func(w http.ResponseWriter, r *http.Request) (any, error) { return l.settings(), nil })
	h("POST "+p+"/settings", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b map[string]string
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		for k, v := range b {
			switch k {
			case "policy.subscription_only", "search.enabled":
				if v != "true" && v != "false" {
					return nil, &apiError{Code: "malformed", Reason: k + " must be true or false", HTTP: 400}
				}
			default:
				// search.destinations and search.billing_note are retired:
				// search uses only ATL's own service and its locked engines.
				return nil, &apiError{Code: "malformed", Reason: "unknown setting " + k, HTTP: 400}
			}
			if err := l.S.SetSetting(k, v, -1); err != nil {
				return nil, err
			}
		}
		// The applied installer identity includes the search state, so the
		// next use reconfigures it; the route identity used by route disable
		// is kept. Turning search off revokes the search relay at once.
		if b["search.enabled"] == "false" {
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			err := l.SB.RevokeAuxiliaryRole(ctx, installer.Installer, sandbox.SearchLinkRole)
			cancel()
			if err != nil {
				return nil, fmt.Errorf("search was turned off, but its relay could not be removed: %w", err)
			}
		}
		return l.settings(), nil
	})
	h("GET "+p+"/catalogue", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.shopView(r.URL.Query().Get("q"))
	})
	h("POST "+p+"/catalogue/discover", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var request ops.DiscoveryRequest
		raw, err := io.ReadAll(io.LimitReader(r.Body, 8193))
		if err != nil || len(raw) > 8192 || contract.DecodeJSON(raw, &request) != nil {
			return nil, &apiError{Code: "discovery_input", Reason: "Supply only a public text query, route, allowance and approval.", HTTP: 400}
		}
		return l.discoverShop(r, request)
	})
	h("POST "+p+"/catalogue/save/{id}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		return l.saveShopEntry(r, r.PathValue("id"))
	})
	h("GET "+p+"/schemas/{name}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		b, err := contract.SchemaFile(r.PathValue("name"))
		if err != nil {
			return nil, &apiError{Code: "not_found", Reason: "unknown schema", HTTP: 404}
		}
		return json.RawMessage(b), nil
	})

	// --- diagnostics and qualification ---
	h("GET "+p+"/diagnostics", func(w http.ResponseWriter, r *http.Request) (any, error) {
		w.Header().Set("Content-Disposition", `attachment; filename="atl-diagnostics.json"`)
		return l.Diagnostics(r.Context()), nil
	})
	h("POST "+p+"/qualification/run", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var q QualRequest
		if err := decode(r, &q); err != nil {
			return nil, err
		}
		return l.track(r, actSpec{Kind: "qualification", Label: "Run qualification", Stage: "collecting evidence", Page: "settings", Key: "qualification", SafeReason: true},
			func(ctx context.Context) (any, error) { return l.RunQualification(ctx, q) })
	})
	h("POST "+p+"/qualification/observe", func(w http.ResponseWriter, r *http.Request) (any, error) {
		var b QualObservation
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		return l.ObserveQualification(b)
	})
	h("GET "+p+"/qualification/report", func(w http.ResponseWriter, r *http.Request) (any, error) {
		w.Header().Set("Content-Disposition", `attachment; filename="atl-qualification-report.json"`)
		return l.QualificationReport()
	})
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteRune('-')
		}
	}
	if b.Len() == 0 {
		return "folder-" + randomHex(3)
	}
	return b.String()
}

func (l *Lab) settings() map[string]any {
	out := map[string]any{}
	for _, k := range []string{"policy.subscription_only", "search.enabled"} {
		v, _, _ := l.S.GetSetting(k)
		out[k] = v
	}
	if out["policy.subscription_only"] == "" {
		out["policy.subscription_only"] = "true"
	}
	if out["search.enabled"] == "" {
		// Unset means "on once a setup with ATL's search service completes".
		out["search.enabled"] = "false"
		if rec := l.bootRecord(); rec == nil || rec.SearchService == nil {
			out["search.enabled"] = "true"
		}
	}
	return out
}

// operationView is GET /operations/{id}: state, current revision/digest,
// current step, permitted actions, redacted progress and error.
func (l *Lab) operationView(id string) (any, error) {
	op, err := l.Ops.Get(id)
	if err != nil {
		return nil, err
	}
	msgs, _ := l.Ops.Messages(id)
	srcs, _ := l.Ops.Sources(id)
	steps, _ := l.S.DB.Query("SELECT step_id, action, state, exit_status, output_truncated, error, started_at, finished_at, substr(output,1,4000) AS output FROM operation_step WHERE operation_id=? ORDER BY revision, seq", id)
	var stepView []map[string]any
	for _, s := range steps {
		stepView = append(stepView, map[string]any{"id": s.Str("step_id"), "action": s.Str("action"), "state": s.Str("state"), "exit_status": s["exit_status"],
			"truncated": s.Int("output_truncated") == 1, "error": s.Str("error"), "output": redact.String(s.Str("output")), "started_at": s.Str("started_at"), "finished_at": s.Str("finished_at")})
	}
	var proposal json.RawMessage
	var unknowns []string
	if op.Revision > 0 {
		b, _, _, err := l.Ops.Proposal(id, op.Revision)
		if err == nil {
			proposal = b
			if p, err := contract.DecodeProposal(b); err == nil {
				unknowns = ops.Unknowns(p)
			}
		}
	}
	report, _ := l.Ops.Report(id)
	charges, _ := l.Routes.Charges(id)
	effects, _ := l.Ops.Effects(id)
	return map[string]any{"operation": op, "permitted_actions": permitted(op), "messages": msgs, "sources": srcs, "steps": stepView, "effects": effects,
		"proposal": proposal, "unknowns": unknowns, "report": report, "installer_charges": charges, "poll_interval_ms": 1000,
		"free_bytes": l.Ops.Capacity()}, nil
}

func permitted(op *ops.Op) []string {
	switch op.State {
	case ops.Researching:
		if op.CurrentStep == "awaiting_owner" {
			return []string{"message", "cancel"}
		}
		return []string{"cancel"}
	case ops.AwaitingApproval:
		return []string{"approve", "reject", "message", "cancel"}
	case ops.Applying:
		return []string{"cancel", "message"}
	case ops.Verifying:
		if op.CurrentStep == "awaiting_owner_observation" {
			return []string{"observe", "cancel"}
		}
		return []string{"cancel"}
	case ops.Interrupted:
		var a []string
		if acts, ok := op.Recovery["actions"].([]any); ok {
			for _, x := range acts {
				a = append(a, fmt.Sprint(x))
			}
		}
		return a
	case ops.Failed, ops.Blocked, ops.Cancelled:
		return []string{"retry"}
	}
	return []string{}
}

// appsView lists apps with lifecycle state, management kind, actual route,
// drift and actions.
func (l *Lab) appsView() (any, error) {
	rows, err := l.S.DB.Query(`SELECT * FROM app WHERE state<>'purged' AND (state<>'cancelled' OR (
management_kind='pending' AND EXISTS (SELECT 1 FROM operation o JOIN operation_step s ON s.operation_id=o.id
WHERE o.app_id=app.id AND o.action='install'))) ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	entries, _ := l.shopEntries()
	for _, a := range rows {
		id := a.Str("id")
		v := map[string]any{"id": id, "name": a.Str("name"), "state": a.Str("state"), "management_kind": a.Str("management_kind"),
			"interface_kind": a.Str("interface_kind"), "private": a.Int("private") == 1, "observed_version": a.Str("observed_version"),
			"cloud_capable": l.cloudCapable(id)}
		saved, _, _ := l.S.GetSetting("catalogue.app:" + id)
		if meta := appShopMetadata(saved, a.Str("target_json"), l.legacyInstallSource(id), entries); meta != nil {
			v["catalogue"] = meta
		}
		if a.Int("private") != 1 {
			if raw, _, _ := l.S.GetSetting("catalogue.logo_candidate:" + id); raw != "" && json.Valid([]byte(raw)) {
				v["logo_candidate"] = json.RawMessage(raw)
			}
		}
		if m := a.Str("manifest_json"); m != "" {
			v["manifest"] = json.RawMessage(m)
		}
		if d, _, _ := l.S.GetSetting("drift:" + id); d != "" && a.Str("state") == "suspended" {
			v["drift"] = json.RawMessage(d)
		}
		if as, _, _ := l.S.GetSetting("assessment:" + id); as != "" {
			v["assessment"] = json.RawMessage(as)
		}
		var latest *ops.Op
		if operations, _ := l.Ops.List(id, 1); len(operations) > 0 {
			latest = operations[0]
			v["latest_operation"] = latest
		}
		var rt ops.Runtime
		if json.Unmarshal([]byte(a.Str("runtime_json")), &rt) == nil {
			v["ports"] = rt.Ports
		}
		state, observed := l.launcherState(id, a.Str("management_kind"), a.Str("state"), a.Str("runtime_json"))
		v["launcher_state"], v["runtime_observed"] = state, observed
		v["actions"] = launcherActions(a.Str("management_kind"), state, observed)
		// An active operation owns the app: conflicting mutations are not
		// offered as executable (the backend refuses them regardless).
		if act := l.activeOpFor(id); act != "" {
			v["actions"] = conflictFree(v["actions"].([]string))
			v["active_operation"] = act
		}
		if latest != nil && latest.Action == "install" && latest.State == ops.Interrupted && a.Str("management_kind") == "pending" {
			v["actions"] = []string{ops.ActCleanupFailed, ops.ActDiscardFailed}
		}
		if latest != nil && latest.Action == "update" && state == "stopped" &&
			(latest.State == ops.Interrupted || latest.State == ops.Failed || latest.State == ops.Cancelled) {
			v["actions"] = append(v["actions"].([]string), ops.ActRollbackSafely)
		}
		if latest != nil && latest.Action == "update" && latest.State == ops.Interrupted {
			if allowed, _ := latest.Recovery["actions"].([]any); slices.Contains(allowed, any("resume")) {
				v["actions"] = append(v["actions"].([]string), ops.ActRetrySameVersion)
			}
		}
		if a.Str("state") == ops.AppCleanupIncomplete {
			v["cleanup"] = l.Ops.CleanupState(id)
		}
		out = append(out, v)
	}
	return out, nil
}

func appActions(kind, state string) []string {
	if kind == "external" || kind == "shortcut" {
		if state == "removed" {
			return []string{}
		}
		return []string{"launch", "remove_keep_data"}
	}
	if kind == "pending" {
		switch state {
		case "failed", "cancelled", "install_incomplete":
			return []string{ops.ActCleanupFailed, ops.ActDiscardFailed}
		case ops.AppCleanupIncomplete:
			return []string{"retry_cleanup"}
		}
		return []string{}
	}
	switch state {
	case "ready":
		return []string{"launch", "stop", "configure", "repair", "update", "remove_keep_data", "uninstall"}
	case "stopped", "suspended":
		return []string{"start", "repair", "update", "remove_keep_data", "uninstall"}
	case "failed":
		return []string{"repair", "remove_keep_data", "uninstall"}
	case ops.AppRetained:
		return []string{"reinstall", "delete_retained_data"}
	case ops.AppCleanupIncomplete:
		return []string{"retry_cleanup"}
	case ops.AppInspectionRequired:
		return []string{"inspect"}
	}
	return []string{}
}

func (l *Lab) launch(ctx context.Context, r *http.Request, id string) (any, error) {
	a, err := l.S.DB.QueryRow("SELECT * FROM app WHERE id=?", id)
	if err != nil {
		return nil, &apiError{Code: "not_found", Reason: "app not found", HTTP: 404}
	}
	man, err := contract.DecodeManifest([]byte(a.Str("manifest_json")))
	if err != nil {
		return nil, &apiError{Code: "unsupported", Reason: "the app has no manifest", HTTP: 422}
	}
	if a.Int("private") == 1 {
		var rt ops.Runtime
		_ = json.Unmarshal([]byte(a.Str("runtime_json")), &rt)
		return l.openPrivate(ctx, r, id, man, &rt)
	}
	switch man.Launch.Kind {
	case "url":
		if man.ManagementKind == "shortcut" {
			return map[string]any{"kind": "url", "url": *man.Launch.Target, "note": "Opens in your browser; ATL does not manage this service."}, nil
		}
		return map[string]any{"kind": "url", "url": *man.Launch.Target}, nil
	case "launcher":
		return map[string]any{"kind": "launcher", "launched": l.Host.Launch(*man.Launch.Target) == nil}, nil
	case "service":
		var rt ops.Runtime
		_ = json.Unmarshal([]byte(a.Str("runtime_json")), &rt)
		path := "/"
		if man.Launch.Target != nil {
			path = *man.Launch.Target
		}
		for _, pm := range rt.Ports {
			if man.Launch.PortName != nil && pm.Name == *man.Launch.PortName {
				internal := fmt.Sprintf("http://%s:%d%s", resources.UniqueAlias(id, rt.ServiceID), pm.ContainerPort, path)
				// An API is shown as its full endpoint; ATL never opens a
				// browser on it (audit 6a39fbb L3).
				if man.InterfaceKind == "api" {
					v := map[string]any{"kind": "api", "endpoint": internal, "exposure": "app network only (other ATL apps reach it through an endpoint grant)"}
					if pm.HostPort > 0 {
						v["endpoint"] = fmt.Sprintf("http://127.0.0.1:%d%s", pm.HostPort, path)
						v["exposure"] = "loopback only"
					}
					return v, nil
				}
				if pm.HostPort > 0 {
					return map[string]any{"kind": "url", "url": fmt.Sprintf("http://127.0.0.1:%d%s", pm.HostPort, path), "exposure": "loopback only"}, nil
				}
				return map[string]any{"kind": "endpoint", "endpoint": internal + " on the app's private network",
					"exposure": "not published; request loopback publication through a configure plan"}, nil
			}
		}
	case "argv":
		return map[string]any{"kind": "cli", "argv": man.Launch.Argv, "note": "Verified command; Run executes exactly this in the running app (output bounded)."}, nil
	}
	return nil, &apiError{Code: "unsupported", Reason: "no launch target", HTTP: 422}
}

func (l *Lab) folderFiles(id string) (any, error) {
	res, err := l.Reg.Get(id)
	if err != nil || res.Kind != "folder" {
		return nil, &apiError{Code: "not_found", Reason: "folder not found", HTTP: 404}
	}
	var out []map[string]any
	n := 0
	_ = filepath.WalkDir(res.Location, func(p string, d os.DirEntry, err error) error {
		if err != nil || n >= 500 {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			fi, _ := d.Info()
			rel, _ := filepath.Rel(res.Location, p)
			out = append(out, map[string]any{"path": rel, "bytes": fi.Size()})
			n++
		}
		return nil
	})
	return out, nil
}

func (l *Lab) workspace(ctx context.Context) (any, error) {
	res, _ := l.Reg.List("")
	apps, _ := l.S.DB.Query("SELECT id, name, state FROM app WHERE management_kind='managed' AND state NOT IN ('removed','retained','purged','cleanup_incomplete','inspection_required')")
	type cell struct {
		Desired  string `json:"desired"`
		Observed string `json:"observed"`
		Drift    bool   `json:"drift"`
	}
	matrix := map[string]map[string]cell{}
	for _, a := range apps {
		id := a.Str("id")
		row := map[string]cell{}
		gs, _ := l.Reg.Grants(id, "", "committed", "provisional")
		for _, g := range gs {
			row[g.ResourceID] = cell{Desired: g.Mode, Observed: "unknown"}
		}
		r, _ := l.S.DB.QueryRow("SELECT runtime_json FROM app WHERE id=?", id)
		var rt ops.Runtime
		if json.Unmarshal([]byte(r.Str("runtime_json")), &rt) == nil && rt.ContainerID != "" {
			if cs, err := l.Eng.Inspect(ctx, rt.ContainerID); err == nil && len(cs) == 1 {
				obs := map[string]string{}
				for _, m := range cs[0].Mounts {
					mode := "read"
					if m.RW {
						mode = "read_write"
					}
					obs[m.Source] = mode
				}
				for _, x := range res {
					if x.Kind != "folder" && x.Kind != "model" {
						continue
					}
					o, seen := obs[x.Location]
					c := row[x.ID]
					if !seen {
						o = "none"
					}
					c.Observed = o
					if c.Desired == "" {
						c.Desired = "none"
					}
					c.Drift = o != "none" && (c.Desired == "none" || (c.Desired == "read" && o == "read_write"))
					row[x.ID] = c
				}
			}
		}
		matrix[id] = row
	}
	usage, uerr := l.Eng.ImageUsage(ctx)
	ms, _ := l.Models.List()
	unbounded, logErr := l.unboundedContainerLogs(ctx)
	var legacy json.RawMessage
	if l.safetyStore {
		if row, err := l.S.DB.QueryRow(`SELECT result_json FROM maintenance WHERE action='legacy_reconcile'
AND substr(id,1,17)='legacy_migration_' AND state='succeeded' ORDER BY updated_at DESC LIMIT 1`); err == nil {
			body := json.RawMessage(row.Str("result_json"))
			if json.Valid(body) {
				legacy = body
			}
		}
	}
	return map[string]any{"engine": l.Probe(), "resources": res, "matrix": matrix, "models": ms, "image_usage": usage,
		"image_usage_error": errString(uerr), "capacity": l.Ops.Capacity(),
		"unbounded_container_logs": unbounded, "container_log_policy_error": errString(logErr), "legacy_ownership": legacy,
		"note": "Shared image layers and model files are counted once in physical totals. Deleting data is logical until the engine reclaims space; observed free space is shown separately."}, nil
}

func (l *Lab) unboundedContainerLogs(ctx context.Context) ([]string, error) {
	ids, err := l.Eng.ListContainers(ctx, map[string]string{engine.LabelManaged: "true"})
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	containers, err := l.Eng.Inspect(ctx, ids...)
	if err != nil || len(containers) != len(ids) {
		return nil, errors.New("ATL container log limits could not be verified")
	}
	var unbounded []string
	for _, c := range containers {
		if c.Labels[engine.LabelManaged] != "true" {
			return nil, errors.New("ATL container inventory changed during log inspection")
		}
		if !c.HasBoundedLogs() {
			unbounded = append(unbounded, c.Name)
		}
	}
	return unbounded, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return redact.String(err.Error())
}

// hashRegularFile resolves a model path to its real location (which is what
// ATL stores and mounts; execution refuses if it later resolves elsewhere)
// and hashes it.
func hashRegularFile(p string) (string, string, int64, error) {
	if !filepath.IsAbs(p) {
		return "", "", 0, errors.New("use an absolute path")
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", "", 0, err
	}
	fi, err := os.Lstat(real)
	if err != nil || !fi.Mode().IsRegular() {
		return "", "", 0, errors.New("model must be a regular file")
	}
	f, err := os.Open(real)
	if err != nil {
		return "", "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", "", 0, err
	}
	return real, "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}
