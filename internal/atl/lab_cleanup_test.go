package atl

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ownership"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func TestLabCleanupRetainsDataByDefaultAndRetiresMarkerLast(t *testing.T) {
	checkLabCleanupRetirement(t, "keep", false)
}

func TestLabCleanupPurgesAnAttachedVolumeAndRecoversMarkerReceipt(t *testing.T) {
	checkLabCleanupRetirement(t, "marker", true)
}

func TestLabCleanupObservesInterruptedRemovalAndKeepsUnattemptedData(t *testing.T) {
	t.Run("parent_deletes_data", func(t *testing.T) {
		checkLabCleanupRetirement(t, "interruption", true)
	})
	t.Run("parent_keeps_data", func(t *testing.T) {
		checkLabCleanupRetirement(t, "interruption", false)
	})
}

func checkLabCleanupRetirement(t *testing.T, scenario string, deleteData bool) {
	t.Helper()
	ctx := t.Context()
	s, err := store.Open(filepath.Join(t.TempDir(), "config", "atl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	fake := testutil.NewFakeEngine()
	l := &Lab{S: s, Eng: engine.Engine{R: fake}}
	claim, err := ownership.AcquireFresh(ctx, l.Eng, s)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := s.BeginBootstrapMaintenance("app-setup", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	const data = "atl_fixture_data"
	id := strings.Repeat("d", 64)
	var runtimeID string
	for i, object := range []store.OwnedObject{
		{Kind: "container", Locator: "atl_fixture_writer", Creation: "fixture-step"},
		{Kind: "volume", Locator: data, Creation: "fixture-volume"},
	} {
		object.LabID, object.EngineID, object.Scope, object.OwnerID, object.Provenance, object.ConfigDigest = claim.LabID, claim.EngineID, "app", "fixture", "created", "approved"
		role := "runtime"
		if object.Kind == "volume" {
			role = "data"
		}
		recorded, err := s.BeginObjectAcquisition(setup.ID, i, object, store.ObjectReference{OwnerType: "app", OwnerID: "fixture", Role: role})
		if err != nil {
			t.Fatal(err)
		}
		identity := id
		if object.Kind == "container" {
			runtimeID = recorded.ID
			fake.Containers[id] = &testutil.FakeContainer{ID: id, Name: object.Locator, Networks: []string{"none"}, Running: true,
				Mounts: []map[string]any{{"Type": "volume", "Name": data, "Destination": "/data", "RW": true}},
				Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: "fixture", engine.LabelRole: "app", engine.LabelStep: object.Creation}}
		} else {
			if err := l.Eng.EnsureVolume(ctx, data, map[string]string{engine.LabelCreated: object.Creation}); err != nil {
				t.Fatal(err)
			}
			volume, err := l.Eng.InspectVolume(ctx, data)
			if err != nil {
				t.Fatal(err)
			}
			identity = volume.Identity()
		}
		if err := s.ObserveObjectAcquisition(setup.ID, i, identity, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinishMaintenance(setup.ID, store.MaintenanceSucceeded, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	objects, err := s.OwnedObjects(claim.LabID)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range objects {
		if object.Kind == "volume" {
			if err := s.UpdateObjectReference(object.ID, object.Revision, store.ObjectReference{OwnerType: "container", OwnerID: runtimeID, Role: "runtime"}, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	run := func(deleteData bool, key string) labCleanupResult {
		t.Helper()
		m, _, err := l.previewLabCleanup(ctx, deleteData)
		if err != nil {
			t.Fatal(err)
		}
		admitted, err := s.ConfirmMaintenance(m.ID, m.Digest, key, 0)
		if err != nil {
			t.Fatal(err)
		}
		result, err := l.runLabCleanup(ctx, admitted)
		if err != nil || result.State != store.MaintenanceSucceeded {
			t.Fatalf("cleanup outcome: %+v %v", result, err)
		}
		return result
	}
	switch scenario {
	case "interruption":
		if err := s.DB.Script(`CREATE TRIGGER lose_removal_receipt BEFORE UPDATE ON lifecycle_effect
WHEN NEW.effect='remove' AND NEW.kind='container' AND NEW.state='done'
BEGIN SELECT RAISE(ABORT,'lost container receipt'); END`); err != nil {
			t.Fatal(err)
		}
		m, _, err := l.previewLabCleanup(ctx, deleteData)
		if err != nil {
			t.Fatal(err)
		}
		admitted, err := s.ConfirmMaintenance(m.ID, m.Digest, "interrupted-removal", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.runLabCleanup(ctx, admitted); err == nil || fake.Containers[id] != nil || fake.Volumes[data] == nil {
			t.Fatalf("the fixture did not stop after the container removal: %v", err)
		}
		if err := s.DB.Script("DROP TRIGGER lose_removal_receipt"); err != nil {
			t.Fatal(err)
		}
		if err := l.observeInterruptedLabCleanup(ctx, admitted.Maintenance); err != nil {
			t.Fatal(err)
		}
		m, err = s.Maintenance(m.ID)
		if err != nil || m.State != store.MaintenanceAttention || deleteData && !strings.Contains(m.Result, "not_attempted") || fake.Volumes[data] == nil {
			t.Fatalf("observation failed or consumed remaining data: %+v %v", m, err)
		}
		l.shutdown.maintenance = m.ID
		previewRetry := func(path, consent string) *httptest.ResponseRecorder {
			t.Helper()
			body := `{"action":"remove_lab","parent":"` + m.ID + `"` + consent + `}`
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			if path != maintenancePreviewPath {
				request.SetPathValue("action", "remove_lab")
			}
			response := httptest.NewRecorder()
			l.previewMaintenance(response, request)
			return response
		}
		conflicting := previewRetry(maintenancePreviewPath, `,"delete_managed_data":`+strconv.FormatBool(!deleteData))
		if conflicting.Code != http.StatusConflict || !strings.Contains(conflicting.Body.String(), "conflicts with the parent cleanup plan") {
			t.Fatalf("conflicting retry consent returned %d: %s", conflicting.Code, conflicting.Body)
		}
		matching := previewRetry(maintenancePreviewPath, `,"delete_managed_data":`+strconv.FormatBool(deleteData))
		legacy := previewRetry(maintenancePath+"/remove_lab/preview", "")
		var retry struct {
			ID, Digest string
			Preview    store.LabCleanupPreview
		}
		if matching.Code != http.StatusOK || json.Unmarshal(matching.Body.Bytes(), &retry) != nil ||
			retry.Preview.DeleteData != deleteData || retry.Preview.RetryOf != m.ID ||
			len(retry.Preview.Targets) != 1 || retry.Preview.Targets[0].Object.Locator != data {
			t.Fatalf("matching retry did not preserve the parent plan: %d %s", matching.Code, matching.Body)
		}
		var legacyRetry struct{ Digest string }
		if legacy.Code != http.StatusOK || json.Unmarshal(legacy.Body.Bytes(), &legacyRetry) != nil || legacyRetry.Digest != retry.Digest {
			t.Fatalf("legacy retry did not retain the parent consent: %d %s", legacy.Code, legacy.Body)
		}
		admitted, err = s.ConfirmMaintenance(retry.ID, retry.Digest, "confirmed-remaining", 0)
		if err != nil || !admitted.Acquired {
			t.Fatalf("fresh retry did not acquire the same maintenance gate: %+v %v", admitted, err)
		}
		active, err := s.ActiveMaintenance()
		if err != nil || active.ID != retry.ID || active.ParentID != m.ID || fake.Volumes[data] == nil {
			t.Fatalf("continuation lost parent gate evidence or touched data before execution: %+v %v", active, err)
		}
		if result, err := l.runLabCleanup(ctx, admitted); err != nil || result.State != store.MaintenanceSucceeded || result.Retired != deleteData {
			t.Fatalf("retried cleanup did not finish as approved: %+v %v", result, err)
		}
		if (fake.Volumes[data] == nil) != deleteData {
			t.Fatal("retried cleanup did not honor the approved data disposition")
		}
		if !deleteData {
			return
		}
	case "marker":
		if err := s.DB.Script(`CREATE TRIGGER fail_final_retirement BEFORE UPDATE ON maintenance
WHEN NEW.action='remove_lab' AND NEW.state='succeeded' BEGIN SELECT RAISE(ABORT,'receipt unavailable'); END`); err != nil {
			t.Fatal(err)
		}
		m, _, err := l.previewLabCleanup(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		admitted, err := s.ConfirmMaintenance(m.ID, m.Digest, "purge-attached", 0)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := l.runLabCleanup(ctx, admitted); err == nil || result.Retired || fake.Volumes[data] != nil || fake.Volumes[engine.LabOwnerVolume] != nil {
			t.Fatalf("attached volume or marker did not reach the expected receipt gap: %+v %v", result, err)
		}
		if err := s.DB.Script("DROP TRIGGER fail_final_retirement"); err != nil {
			t.Fatal(err)
		}
		if state, err := ownership.ObserveLabRetirement(ctx, l.Eng, s); err != nil || state != "retired" {
			t.Fatalf("marker absence did not recover the final receipt: %s %v", state, err)
		}
	case "keep":
		if result := run(false, "keep"); result.Retired || fake.Containers[id] != nil || fake.Volumes[data] == nil || fake.Volumes[engine.LabOwnerVolume] == nil {
			t.Fatalf("default cleanup changed retained data or marker: %+v", result)
		}
		if result := run(true, "delete"); !result.Retired {
			t.Fatalf("observed full cleanup did not retire: %+v", result)
		}
	}
	if _, err := l.Eng.InspectVolume(ctx, data); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("confirmed app data survived: %v", err)
	}
	var removed []string
	for _, cmd := range fake.Calls {
		if len(cmd) == 3 && cmd[0] == "volume" && cmd[1] == "rm" {
			removed = append(removed, cmd[2])
		}
	}
	if strings.Join(removed, ",") != data+","+engine.LabOwnerVolume {
		t.Fatalf("retirement marker was not removed last: %v", removed)
	}
	if _, err := ownership.AcquireFresh(ctx, l.Eng, s); err == nil {
		t.Fatal("retired metadata silently reclaimed the engine")
	}
	if err := s.SetSetting("historical.fixture", "kept", -1); err != nil {
		t.Fatal(err)
	}
	fresh, preview, err := ownership.PreviewFreshLab(ctx, l.Eng, s)
	if err != nil || preview.PreviousLab != claim.LabID {
		t.Fatalf("fresh lab preview lost prior identity: %+v %v", preview, err)
	}
	if fake.Volumes[engine.LabOwnerVolume] != nil {
		t.Fatal("preview created a claim")
	}
	if _, err := ownership.ConfirmFreshLab(ctx, l.Eng, s, fresh.ID, fresh.Digest, "fresh-lab"); err != nil {
		t.Fatal(err)
	}
	current, err := ownership.VerifyEstablished(ctx, l.Eng, s)
	if err != nil || current.LabID == claim.LabID || fake.Volumes[data] != nil {
		t.Fatalf("fresh approval reused the previous lab or recreated its data: %+v %v", current, err)
	}
	if history, _, err := s.GetSetting("historical.fixture"); err != nil || history != "kept" {
		t.Fatalf("fresh claim changed prior metadata: %q %v", history, err)
	}
}
