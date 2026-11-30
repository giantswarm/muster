package runs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/admission"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type sdlcManifests struct {
	procedures map[string]v1.Procedure
	queues     map[string]v1.Queue
	triggers   map[string]v1.Trigger
	rawDocs    map[string][]byte
}

// loadSDLCFixture reads the SDLC fixture the scenarios apply, the contract
// itself rather than a copy of it.
func loadSDLCFixture(t *testing.T) sdlcManifests {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testing", "fixtures", "sdlc-phase1", "sdlc.yaml"))
	require.NoError(t, err)

	out := sdlcManifests{
		procedures: map[string]v1.Procedure{},
		queues:     map[string]v1.Queue{},
		triggers:   map[string]v1.Trigger{},
		rawDocs:    map[string][]byte{},
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		trimmed := strings.TrimSpace(doc)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") && !strings.Contains(trimmed, "apiVersion:") {
			continue
		}
		var header struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(trimmed), &header))
		if header.Kind == "" {
			continue
		}
		out.rawDocs[header.Kind+"/"+header.Metadata.Name] = []byte(trimmed)
		switch header.Kind {
		case "Procedure":
			var p v1.Procedure
			require.NoError(t, yaml.UnmarshalStrict([]byte(trimmed), &p), "strict decode Procedure %s", header.Metadata.Name)
			out.procedures[p.Name] = p
		case "Queue":
			var q v1.Queue
			require.NoError(t, yaml.UnmarshalStrict([]byte(trimmed), &q), "strict decode Queue %s", header.Metadata.Name)
			out.queues[q.Name] = q
		case "Trigger":
			var tr v1.Trigger
			require.NoError(t, yaml.UnmarshalStrict([]byte(trimmed), &tr), "strict decode Trigger %s", header.Metadata.Name)
			out.triggers[tr.Name] = tr
		}
	}
	return out
}

func validateAgainstCRD(t *testing.T, crdFile string, doc []byte) {
	t.Helper()
	crdRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "helm", "muster-crds", "files", "crds", crdFile))
	require.NoError(t, err)
	var crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(crdRaw, &crd))
	require.NotEmpty(t, crd.Spec.Versions)

	var obj map[string]any
	require.NoError(t, yaml.Unmarshal(doc, &obj))
	specSchema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	validateSchemaNode(t, &specSchema, obj["spec"], crdFile+".spec")
}

func validateSchemaNode(t *testing.T, s *apiextensionsv1.JSONSchemaProps, v any, path string) {
	t.Helper()
	if s == nil {
		return
	}
	if v == nil {
		require.True(t, s.Nullable || (s.XPreserveUnknownFields != nil && *s.XPreserveUnknownFields), "%s: null value on non-nullable schema", path)
		return
	}
	if len(s.Enum) > 0 {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		var matched bool
		for _, allowed := range s.Enum {
			if bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(allowed.Raw)) {
				matched = true
				break
			}
		}
		require.True(t, matched, "%s: value %s not in enum", path, string(raw))
	}
	if s.XPreserveUnknownFields != nil && *s.XPreserveUnknownFields {
		return
	}
	switch s.Type {
	case "object":
		m, ok := v.(map[string]any)
		require.True(t, ok, "%s: expected object, got %T", path, v)
		for _, req := range s.Required {
			_, present := m[req]
			require.True(t, present, "%s: missing required field %q", path, req)
		}
		for k, val := range m {
			if prop, exists := s.Properties[k]; exists {
				validateSchemaNode(t, &prop, val, path+"."+k)
				continue
			}
			if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
				validateSchemaNode(t, s.AdditionalProperties.Schema, val, path+"."+k)
				continue
			}
			t.Fatalf("%s.%s: unknown field would be pruned by CRD schema", path, k)
		}
	case "array":
		items, ok := v.([]any)
		require.True(t, ok, "%s: expected array, got %T", path, v)
		if s.Items != nil && s.Items.Schema != nil {
			for i, item := range items {
				validateSchemaNode(t, s.Items.Schema, item, path+"["+string(rune('0'+i%10))+"]")
			}
		}
	case "string":
		_, ok := v.(string)
		require.True(t, ok, "%s: expected string, got %T", path, v)
	case "boolean":
		_, ok := v.(bool)
		require.True(t, ok, "%s: expected boolean, got %T", path, v)
	case "integer", "number":
		_, ok := v.(float64)
		require.True(t, ok, "%s: expected number, got %T", path, v)
	}
}

func TestSDLCFixtureStrictDecodeCompileAndCRDSchema(t *testing.T) {
	m := loadSDLCFixture(t)
	require.Contains(t, m.procedures, "sdlc")
	require.Contains(t, m.procedures, "sdlc-change")
	require.Contains(t, m.queues, "sdlc-start")
	require.Contains(t, m.triggers, "sdlc-items")

	for name, p := range m.procedures {
		t.Run("Procedure/"+name, func(t *testing.T) {
			validateAgainstCRD(t, "muster.giantswarm.io_procedures.yaml", m.rawDocs["Procedure/"+name])
			rev, err := engine.Compile(name, "uid-"+name, 1, p.Spec)
			require.NoError(t, err)
			assert.Equal(t, v1.ProcedureModeDryRun, rev.Spec.Mode)
		})
	}
	for name, q := range m.queues {
		t.Run("Queue/"+name, func(t *testing.T) {
			validateAgainstCRD(t, "muster.giantswarm.io_queues.yaml", m.rawDocs["Queue/"+name])
			_, err := admission.Compile(q.Spec)
			require.NoError(t, err)
		})
	}
	for name := range m.triggers {
		t.Run("Trigger/"+name, func(t *testing.T) {
			validateAgainstCRD(t, "muster.giantswarm.io_triggers.yaml", m.rawDocs["Trigger/"+name])
		})
	}
}

func setupSDLCHarness(t *testing.T, trusted []string) *harness {
	t.Helper()
	m := loadSDLCFixture(t)
	h := newHarness(t)
	h.trustedServers = trusted
	h.restart()

	for name, p := range m.procedures {
		raw, err := yaml.Marshal(p.Spec)
		require.NoError(t, err)
		proc := h.applyProcedure(name, 1, string(raw))
		require.Equal(t, int64(1), proc.Status.CurrentRevision, "%s: %+v", name, proc.Status.Conditions)
	}
	q := m.queues["sdlc-start"]
	q.Namespace = ns
	q.Generation = 1
	require.NoError(t, h.client.Create(h.ctx, &q))
	return h
}

// pollGates polls every gate a queue reads, as the controller's workers do.
func (h *harness) pollGates() {
	h.c.gateReads.mu.Lock()
	var gates []item
	for k := range h.c.gateReads.sources {
		gates = append(gates, sourceItem(k.ns, k.Source))
	}
	h.c.gateReads.mu.Unlock()
	for _, it := range gates {
		h.c.pollGate(h.ctx, it)
	}
}

func TestSDLCDryRunQueuesClaimsAndStopsAtOfferedTask(t *testing.T) {
	h := setupSDLCHarness(t, []string{"pro", "plans", "agent-manager", "repos", "devctl", "beekeeper", "klaus"})
	principal := registerPrincipals(t).p.Subject()
	h.serve("pro.get_issue_details", true, text(`{
		"issue":"org-a/items#601","number":601,"status":"Up Next","closed":false,
		"assignee":"alice","priority":{"index":1},"openBlockedBy":[],"updatedAt":"2026-11-23T09:00:00Z"
	}`))
	h.serve("plans.read_spec", true, text(`{
		"criteria":[{"text":"Show expiry","proof":""}],
		"repos":[{"repo":"org-a/service-a","name":"expiry","after":[]}],
		"footprint":["web/account/"]
	}`))
	h.serve("agent-manager.list_organization_members", true, text(`{"logins":["alice","bob"]}`))
	h.serve("beekeeper.capacity", true, text(`{"available":true,"reason":""}`))
	h.serve("repos.get_repository", true, text(`{"team":"team-a","app":"web","testTarget":null}`))
	h.serve("devctl.pr_get", true, text(`{}`))
	h.serve("pro.claim_issue", false, text(`{"won":true}`))
	h.serve("pro.update_issue_field", false, text(`{"updated":true}`))
	h.serve("beekeeper.context_bundle", false, text(`{"bundle":"real"}`))
	h.serve("beekeeper.offer_task", false, text(`{"handle":"t-1"}`))
	h.serve("beekeeper.task", true, text(`{"ended":false}`))

	h.createRun("sdlc-601", "sdlc", "org-a/items#601")
	h.reconcile("sdlc-601")
	require.Equal(t, "QUEUED", h.get("sdlc-601").Status.State)

	// Poll the capacity gate and admit the dry run.
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("sdlc-start")))
	h.pollGates()
	// The grant uses an earlier gate answer. Its reader may be gone when
	// another leader delivers the grant to this run.
	h.clock.Step(time.Second)
	require.NoError(t, h.c.reconcileQueue(h.ctx, key("sdlc-start")))
	h.restart()
	h.reconcile("sdlc-601")

	parent := h.get("sdlc-601")
	require.Equal(t, "CHANGES", parent.Status.State)
	require.Len(t, parent.Status.Children["changes"], 1)

	childName := parent.Status.Children["changes"][0]
	cr := h.get(childName)
	cr.UID = types.UID("uid-" + childName)
	require.NoError(t, h.client.Update(h.ctx, cr))
	h.reconcile(childName)

	child := h.get(childName)
	require.True(t, child.Status.Ended, "child status: %+v", child.Status)
	assert.Equal(t, engine.OutcomeDryRun, child.Status.Outcome)
	require.NotNil(t, child.Status.DryRun)
	require.NotNil(t, child.Status.DryRun.StoppedAt)
	assert.Equal(t, "IMPLEMENTING", child.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "impl", child.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, engine.DryRunWhyStartWouldFollow, child.Status.DryRun.StoppedAt.Why)
	childHeld := h.heldRows(childName)
	require.Len(t, childHeld, 2)
	assert.Equal(t, "context", childHeld[0].Step)
	assert.Equal(t, "impl", childHeld[1].Step)
	assert.True(t, bytes.Contains(childHeld[1].Arguments, []byte(`"context":"dry-run"`)))

	// Reconciling parent after child ends dryRun ends parent dryRun and frees the queue lease.
	h.reconcile("sdlc-601")
	parent = h.get("sdlc-601")
	assert.True(t, parent.Status.Ended)
	assert.Equal(t, engine.OutcomeDryRun, parent.Status.Outcome)
	require.NotNil(t, parent.Status.DryRun)
	require.NotNil(t, parent.Status.DryRun.StoppedAt)
	assert.Equal(t, "CHANGES", parent.Status.DryRun.StoppedAt.State)
	assert.Equal(t, "changes", parent.Status.DryRun.StoppedAt.Step)
	assert.Equal(t, engine.DryRunWhyUnknownResult, parent.Status.DryRun.StoppedAt.Why)
	require.NotNil(t, parent.Status.Admission.Inputs)
	assert.Equal(t, t0.Format(time.RFC3339), parent.Status.Admission.Inputs.Gates["capacity"])
	assert.Equal(t, t0.Add(time.Second), parent.Status.Admission.Since.UTC())
	rows, err := h.memory.List(h.ctx, string(parent.UID))
	require.NoError(t, err)
	var capacityRows int
	for _, row := range rows {
		if row.Kind == "called" || row.Kind == "observed" {
			assert.Equal(t, principal, row.Principal, "%s %s %s", row.Kind, row.Step, row.Tool)
		}
		if row.Kind == "observed" && row.Tool == "beekeeper.capacity" {
			capacityRows++
			assert.Equal(t, "capacity", row.Step)
			assert.JSONEq(t, `{"available":true,"reason":""}`, string(row.Arguments))
		}
	}
	assert.Equal(t, 1, capacityRows)
	assert.Zero(t, h.tools.count("pro.claim_issue"))
	assert.Zero(t, h.tools.count("pro.update_issue_field"))
	assert.Zero(t, h.tools.count("beekeeper.context_bundle"))
	assert.Zero(t, h.tools.count("beekeeper.offer_task"))

	require.NoError(t, h.c.reconcileQueue(h.ctx, key("sdlc-start")))
	var q v1.Queue
	require.NoError(t, h.client.Get(h.ctx, key("sdlc-start"), &q))
	assert.Zero(t, q.Status.Leased, "dry run releases its queue lease when it ends")
}

func TestSDLCDryRunNotReadyUntrustedAndWithdrawn(t *testing.T) {
	t.Run("not-ready holds klaus.todo and stops at refine", func(t *testing.T) {
		h := setupSDLCHarness(t, []string{"pro", "plans", "agent-manager", "klaus"})
		h.serve("pro.get_issue_details", true, text(`{
			"issue":"org-a/items#602","number":602,"status":"Up Next","closed":false,
			"assignee":"alice","priority":{"index":1},"openBlockedBy":[],"updatedAt":"2026-11-23T09:00:00Z"
		}`))
		h.serve("plans.read_spec", true, text(`{"criteria":[],"repos":[],"footprint":[]}`))
		h.createRun("sdlc-602", "sdlc", "org-a/items#602")
		h.reconcile("sdlc-602")

		run := h.get("sdlc-602")
		assert.True(t, run.Status.Ended)
		assert.Equal(t, engine.OutcomeDryRun, run.Status.Outcome)
		assert.Equal(t, 1, run.Status.HeldWrites)
		require.NotNil(t, run.Status.DryRun)
		require.NotNil(t, run.Status.DryRun.StoppedAt)
		assert.Equal(t, "REFINING", run.Status.DryRun.StoppedAt.State)
		assert.Equal(t, "refine", run.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, engine.DryRunWhyUnknownResult, run.Status.DryRun.StoppedAt.Why)
		held := h.heldRows("sdlc-602")
		require.Len(t, held, 1)
		assert.Equal(t, engine.HeldNotListed, held[0].Outcome, "unlisted klaus.todo is held rather than retried")
	})

	t.Run("untrusted plans server holds read_spec and stops at spec", func(t *testing.T) {
		h := setupSDLCHarness(t, []string{"pro", "agent-manager", "klaus"})
		h.serve("pro.get_issue_details", true, text(`{
			"issue":"org-a/items#603","number":603,"status":"Up Next","closed":false,
			"assignee":"alice","priority":{"index":1},"openBlockedBy":[],"updatedAt":"2026-11-23T09:00:00Z"
		}`))
		h.serve("plans.read_spec", true, text(`{"criteria":[{"text":"x","proof":""}],"repos":[{"repo":"org-a/s","name":"x","after":[]}],"footprint":["a/"]}`))
		h.serve("agent-manager.list_organization_members", true, text(`{"logins":["alice"]}`))
		h.createRun("sdlc-603", "sdlc", "org-a/items#603")
		h.reconcile("sdlc-603")

		run := h.get("sdlc-603")
		assert.True(t, run.Status.Ended)
		assert.Equal(t, engine.OutcomeDryRun, run.Status.Outcome)
		assert.Equal(t, 1, run.Status.HeldWrites)
		require.NotNil(t, run.Status.DryRun)
		require.NotNil(t, run.Status.DryRun.StoppedAt)
		assert.Equal(t, "ELIGIBLE", run.Status.DryRun.StoppedAt.State)
		assert.Equal(t, "spec", run.Status.DryRun.StoppedAt.Step)
		assert.Equal(t, engine.DryRunWhyUnknownResult, run.Status.DryRun.StoppedAt.Why)
		assert.Zero(t, h.tools.count("plans.read_spec"))
		assert.Zero(t, h.tools.count("agent-manager.list_organization_members"))
		held := h.heldRows("sdlc-603")
		require.Len(t, held, 1)
		assert.Equal(t, engine.HeldHintNotTrusted, held[0].Outcome)
	})

	t.Run("withdrawn before any write keeps withdrawn outcome", func(t *testing.T) {
		h := setupSDLCHarness(t, []string{"pro", "plans", "agent-manager"})
		h.serve("pro.get_issue_details", true, text(`{
			"issue":"org-a/items#604","number":604,"status":"Backlog","closed":false,
			"assignee":"alice","priority":{"index":1},"openBlockedBy":[],"updatedAt":"2026-11-23T09:00:00Z"
		}`))
		h.createRun("sdlc-604", "sdlc", "org-a/items#604")
		h.reconcile("sdlc-604")

		run := h.get("sdlc-604")
		assert.True(t, run.Status.Ended)
		assert.Equal(t, v1.ProcedureModeDryRun, run.Status.Mode)
		assert.Equal(t, "withdrawn", run.Status.Outcome)
		assert.Zero(t, run.Status.HeldWrites)
		assert.Nil(t, run.Status.DryRun)
	})
}
