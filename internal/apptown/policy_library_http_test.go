package apptown

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/flokkit/apptown/internal/apptown/adoption"
	"github.com/flokkit/apptown/internal/apptown/dbschema"
	"github.com/flokkit/apptown/internal/apptown/schema"
	"github.com/flokkit/apptown/internal/apptown/wow"
	"github.com/flokkit/apptown/internal/ids/idstest"
)

func TestPolicyLibraryHTTPPinsAdoptionAndReportsUsage(t *testing.T) {
	t.Parallel()
	a := authzActors(t)
	h := a.Handler()
	seedLibraryWorkflow(t, a, idstest.N(1), "review", `apiVersion: apptown.dev/v1
kind: Workflow
metadata: {name: review}
spec: {kind: lifecycle, stages: [{name: work, steps: [{name: accept, uses: approval, with: {means: "reviewed"}}]}]}
`)
	declaration := `{"name":"needs-mail","description":"mail is available","rule":"requireCapabilityBound","with":{"capability":"mailer"}}`
	for _, tc := range []struct {
		who, body string
		code      int
	}{{"outsider", declaration, 403}, {"boss", `{`, 400}, {"boss", `{"name":"bad","rule":"invented"}`, 400}} {
		if w := authzCall(h, tc.who, "POST", "/api/v1/policy-library", tc.body); w.Code != tc.code {
			t.Fatalf("policy refusal: %d %s", w.Code, w.Body.String())
		}
	}
	if w := authzCall(h, "boss", "POST", "/api/v1/policy-library", declaration); w.Code != 200 {
		t.Fatalf("save policy: %d %s", w.Code, w.Body.String())
	}
	if w := authzCall(h, "owner", "POST", "/api/v1/projects/game/policies", `{"fromLibrary":"needs-mail"}`); w.Code != 201 {
		t.Fatalf("adopt: %d %s", w.Code, w.Body.String())
	}
	w := authzCall(h, "owner", "GET", "/api/v1/policy-library", "")
	var out struct {
		Library []struct {
			wow.LibraryPolicy
			AdoptedBy, NonConformant int
			Packs                    []string
			Reading, Fix             string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || len(out.Library) != 1 {
		t.Fatalf("library: %d %s %v", w.Code, w.Body.String(), err)
	}
	p := out.Library[0]
	if p.Name != "needs-mail" || p.AdoptedBy != 1 || p.NonConformant != 1 || p.Packs == nil || p.Reading == "" || p.Fix == "" {
		t.Fatalf("policy projection: %+v", p)
	}
	w = authzCall(h, "owner", "GET", "/api/v1/policy-library/needs-mail/usage", "")
	var usage struct {
		UsedBy []struct {
			Slug       string
			Conformant bool
			Violations []adoption.Violation
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &usage); err != nil || w.Code != 200 || len(usage.UsedBy) != 1 || usage.UsedBy[0].Slug != "game" || usage.UsedBy[0].Conformant || len(usage.UsedBy[0].Violations) == 0 {
		t.Fatalf("usage: %d %s %v", w.Code, w.Body.String(), err)
	}
	if w := authzCall(h, "outsider", "DELETE", "/api/v1/policy-library/needs-mail", ""); w.Code != 403 {
		t.Fatalf("foreign deletion: %d", w.Code)
	}
	if w := authzCall(h, "boss", "DELETE", "/api/v1/policy-library/needs-mail", ""); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if w := authzCall(h, "boss", "DELETE", "/api/v1/policy-library/needs-mail", ""); w.Code != 404 {
		t.Fatalf("repeat delete: %d", w.Code)
	}
	w = authzCall(h, "owner", "GET", "/api/v1/projects/game/policies", "")
	var selected struct {
		Policies   []adoption.Policy
		Violations []adoption.Violation
	}
	if err := json.Unmarshal(w.Body.Bytes(), &selected); err != nil || w.Code != 200 || len(selected.Policies) != 1 || selected.Policies[0].Name != "needs-mail" || selected.Policies[0].Rule != "requireCapabilityBound" || len(selected.Violations) == 0 {
		t.Fatalf("deleting library lost adopted rule: %d %s %v", w.Code, w.Body.String(), err)
	}
	// The project's copy is removed by id; removing it twice is not found,
	// which the owner says without the handler reading the store's error.
	path := fmt.Sprintf("/api/v1/policies/%d", selected.Policies[0].ID)
	for _, code := range []int{200, 404} {
		if w := authzCall(h, "boss", "DELETE", path, ""); w.Code != code {
			t.Fatalf("remove project policy: want %d, got %d %s", code, w.Code, w.Body.String())
		}
	}
}

// A withdrawn workflow with a removed step must be repaired in storage before
// the policy projection reads it; no reader exemption is part of the upgrade.
func TestPolicyLibraryUpgradeRemovesPreBuildShip(t *testing.T) { policyLibraryUpgradeFixture(t) }

func policyLibraryUpgradeFixture(t *testing.T) *App {
	t.Helper()
	a := authzActors(t)
	raw, err := os.ReadFile("dbschema/testdata/ship.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: restore the old stock row; publishing rejects its removed step.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `INSERT INTO lib_workflows(id,name,origin,updated_at) VALUES('00000000-0000-7000-8000-000000000301','ship','stock',now())`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: restore the released YAML that the publisher now rejects.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `INSERT INTO lib_workflow_versions(id,lib_id,version,yaml,created_at,source,signer) VALUES('00000000-0000-7000-8000-000000000302','00000000-0000-7000-8000-000000000301',1,$1,now(),'flokkit','old stock')`, string(raw)); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the schema before runtime controls and other acts;
	// merely lowering its version would replay the new column migrations over
	// existing columns.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE deployments DROP COLUMN runtime_state, DROP COLUMN runtime_actor, DROP COLUMN runtime_at, DROP COLUMN runtime_error, DROP COLUMN act_at, DROP COLUMN serving_release_id, DROP COLUMN serving_attempt_id`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate releases before deployment progress was recorded.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE releases DROP COLUMN stage, DROP COLUMN stage_entered_at, DROP COLUMN failed_stage, DROP COLUMN stage_finished_at`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the schema before the hub registry and rebuilds.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `DROP INDEX integrations_one_hub; ALTER TABLE project_integrations DROP CONSTRAINT no_project_registry; ALTER TABLE runs DROP COLUMN source_commit, DROP COLUMN rebuild_release_id, DROP COLUMN rebuild_from; ALTER TABLE release_requests DROP COLUMN rebuild_pending; ALTER TABLE releases DROP COLUMN need_moves, DROP COLUMN rebuilt_from, DROP COLUMN rebuilt_commit`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the schema before automated summaries and
	// retained scan observations, so their migrations run over their actual inputs.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE guidance_block_versions DROP COLUMN fixes_json; DROP TABLE automated_changes; DROP TABLE scan_observations; ALTER TABLE changes DROP COLUMN automated, DROP COLUMN purge_pending, DROP COLUMN automated_origin`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate schedules before migration 235 retained firing
	// attribution; migration 233 adds these columns only to automated_changes.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE workflow_schedules DROP COLUMN rule_id, DROP COLUMN rule_revision`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate deployment settings before migration 236 and
	// choices before 234; replaying 237 requires the original boolean column.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE deployments DROP COLUMN routine_updates, DROP COLUMN routine_updates_revision; ALTER TABLE release_requests DROP COLUMN routine; DROP TABLE standing_project_choices`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the schema before migration 238 recorded notifications.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `DROP TABLE image_line_readings; DROP TABLE notification_deliveries; DROP TABLE notification_items; DROP TABLE notification_baseline`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the schema before migration 239 removed the
	// recommendation pointer and publication interval classifications.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE packs ADD COLUMN recommended_version BIGINT NOT NULL DEFAULT 0; ALTER TABLE what_if_reviews DROP COLUMN rule_id, DROP COLUMN rule_revision; CREATE TABLE routine_publication_classifications (
 id UUID PRIMARY KEY,
 publication_kind TEXT NOT NULL CHECK (publication_kind IN ('block','pack')),
 publication_id UUID NOT NULL,
 from_version BIGINT NOT NULL CHECK (from_version > 0),
 to_version BIGINT NOT NULL CHECK (to_version > from_version),
 digest TEXT NOT NULL CHECK (digest <> ''),
 issuer_id UUID NOT NULL,
 request_id UUID NOT NULL,
 created_at TIMESTAMPTZ NOT NULL,
 record_json JSONB NOT NULL,
 revocation_json JSONB NOT NULL DEFAULT 'null'::jsonb,
 UNIQUE(issuer_id,request_id)
)`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the schema before stored Janitor conclusions.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE deployments DROP COLUMN checks_owed_at, DROP COLUMN hold; DROP TABLE janitor_projects; DROP INDEX release_events_release_at; DROP INDEX releases_deployment_number`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate deployments before migration 246 stored protection.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE deployments DROP COLUMN protected, DROP COLUMN protected_reason`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: recreate the old timestamp binding columns before replaying
	// the volume-label migration; lowering the stamp alone is not an old schema.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `ALTER TABLE deployment_storage_bindings DROP COLUMN volume_id, ADD COLUMN volume_created TEXT NOT NULL CHECK (volume_created <> ''), ADD COLUMN volume_driver TEXT NOT NULL CHECK (volume_driver <> '')`); err != nil {
		t.Fatal(err)
	}
	// sql-guarantee: this data-only migration needs the pre-upgrade schema stamp.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `UPDATE schema_version SET version=214`); err != nil {
		t.Fatal(err)
	}
	h := a.Handler()
	policy := `{"name":"approval","rule":"requireCapabilityBound","with":{"capability":"scanner"}}`
	if w := authzCall(h, "boss", "POST", "/api/v1/policy-library", policy); w.Code != 200 {
		t.Fatalf("create policy: %d %s", w.Code, w.Body.String())
	}
	// Install through storage because adoption itself is blocked by the stale
	// workflow. The policy-library report must have a project to judge.
	// sql-guarantee: reproduce a pre-upgrade adopted policy alongside the old row.
	if _, err := a.DB.SQL().ExecContext(t.Context(), `INSERT INTO policies(id,project_id,name,rule,config_json,created_at) VALUES('00000000-0000-7000-8000-000000000303','00000000-0001-7000-8000-000000000000','approval','requireCapabilityBound','{"capability":"scanner"}',now())`); err != nil {
		t.Fatal(err)
	}
	before := authzCall(h, "owner", "GET", "/api/v1/policy-library", "")
	if before.Code != 500 || !strings.Contains(before.Body.String(), `unsupported uses`) {
		t.Fatalf("old state did not reproduce failure: %d %s", before.Code, before.Body.String())
	}
	if _, err := dbschema.Migrate(t.Context(), a.DB); err != nil {
		t.Fatal(err)
	}
	a.Ways.SyncStock(t.Context())
	after := authzCall(h, "owner", "GET", "/api/v1/policy-library", "")
	if after.Code != 200 {
		t.Fatalf("upgraded policy library: %d %s", after.Code, after.Body.String())
	}
	_, land, err := a.Ways.WorkflowVersion(t.Context(), "land", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := schema.ParseWorkflowStored([]byte(land)); err != nil {
		t.Fatalf("replacement land: %v", err)
	}
	return a
}
