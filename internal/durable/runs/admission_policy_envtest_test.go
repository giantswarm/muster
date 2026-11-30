package runs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

const (
	policyTestNamespace = "muster"
	policyTestMuster    = "system:serviceaccount:muster:muster"
	policyTestFlux      = "system:serviceaccount:flux-system:kustomize-controller"
	policyTestRunWriter = "system:serviceaccount:org-a:run-writer"
	policyTestCollector = "system:serviceaccount:kube-system:generic-garbage-collector"
	policyTestStranger  = "someone"
	policyTestGroup     = "muster-policy-testers"
)

// proceduresAdmissionPolicy renders the chart's procedures-admission
// template the way the chart does with definitionWriters [Flux] and
// runWriters [run-writer], so the test runs the chart's own CEL.
func proceduresAdmissionPolicy(t *testing.T) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "helm", "muster", "templates", "procedures-admission.yaml"))
	require.NoError(t, err)
	quoted := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return strconv.Quote(string(b))
	}
	text := regexp.MustCompile(`(?s)\{\{/\*.*?\*/\}\}`).ReplaceAllString(string(raw), "")
	text = regexp.MustCompile(`(?m)^\s*\{\{-.*\}\}\s*$\n?`).ReplaceAllString(text, "")
	for directive, value := range map[string]string{
		`{{ $name }}`: "muster-procedures",
		`{{ .definitionWriters | default list | toJson | quote }}`:            quoted([]string{policyTestFlux}),
		`{{ prepend (.runWriters | default list) $muster | toJson | quote }}`: quoted([]string{policyTestMuster, policyTestRunWriter}),
		`{{ $muster | toJson | quote }}`:                                      quoted(policyTestMuster),
	} {
		text = strings.ReplaceAll(text, directive, value)
	}
	require.NotContains(t, text, "{{", "a template directive the test does not render")
	docs := strings.Split(text, "\n---\n")
	require.Len(t, docs, 2)
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(docs[0]), policy))
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(docs[1]), binding))
	return policy, binding
}

// TestProceduresAdmissionPolicyRenders checks, without an API server, that
// the test renders the chart's whole template and that the policy reads the
// subresource through its guarded variable only.
func TestProceduresAdmissionPolicyRenders(t *testing.T) {
	policy, binding := proceduresAdmissionPolicy(t)
	require.Equal(t, "muster-procedures", policy.Name)
	require.Equal(t, "muster-procedures", binding.Spec.PolicyName)
	require.NotEmpty(t, policy.Spec.Variables)
	require.Equal(t, "subResource", policy.Spec.Variables[0].Name)
	for _, v := range policy.Spec.Variables[1:] {
		require.NotContains(t, v.Expression, "request.subResource", "variable %s", v.Name)
	}
	for _, v := range policy.Spec.Validations {
		require.NotContains(t, v.Expression, "request.subResource")
	}
}

// TestProceduresAdmissionPolicyEnvtest runs the chart's procedures admission
// policy on a real kube-apiserver: Flux writes Procedures, Triggers and
// Queues, configured run writers and muster write runs, only muster writes
// Observations and any of their statuses, and the garbage collector may
// delete. A request without a subresource carries no
// subResource key, so a policy that reads it unguarded fails to evaluate and,
// failing closed, refuses every writer but muster; a template test can't see
// that, an API server does.
//
// Requires envtest binaries: run via `make test-envtest`. Skipped otherwise.
func TestProceduresAdmissionPolicyEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via `make test-envtest`")
	}
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "helm", "muster", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	adminCfg, err := testEnv.Start()
	require.NoError(t, err, "start envtest")
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	admin, err := client.New(adminCfg, client.Options{})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: policyTestNamespace}}))
	// RBAC lets every test user write everything, so only the policy refuses.
	require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: policyTestGroup},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"muster.giantswarm.io"}, Resources: []string{"*"}, Verbs: []string{"*"}}},
	}))
	require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: policyTestGroup},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.GroupKind, Name: policyTestGroup}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: policyTestGroup},
	}))
	policy, binding := proceduresAdmissionPolicy(t)
	require.NoError(t, admin.Create(ctx, policy))
	require.NoError(t, admin.Create(ctx, binding))

	as := func(user string) client.Client {
		cfg := rest.CopyConfig(adminCfg)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{policyTestGroup}}
		c, err := client.New(cfg, client.Options{})
		require.NoError(t, err)
		return c
	}
	object := func(kind, name string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetAPIVersion("muster.giantswarm.io/v1alpha1")
		u.SetKind(kind)
		u.SetNamespace(policyTestNamespace)
		u.SetName(name)
		return u
	}
	procedure := func(name string) *unstructured.Unstructured {
		return object("Procedure", name, map[string]any{
			"start":  "DONE",
			"states": map[string]any{"DONE": map[string]any{"transitions": []any{map[string]any{"end": "done"}}}},
		})
	}
	run := func(name string) *unstructured.Unstructured {
		return object("ProcedureRun", name, map[string]any{"procedure": "kept", "subject": name})
	}
	trigger := func(name string) *unstructured.Unstructured {
		return object("Trigger", name, map[string]any{
			"procedure": "kept",
			"subject":   "string(item.due)",
			"source":    map[string]any{"schedule": map[string]any{"cron": "0 * * * *", "timeZone": "UTC"}},
		})
	}
	observation := func(name string) *unstructured.Unstructured {
		return object("Observation", name, map[string]any{"server": "fixture", "tool": "check"})
	}
	queue := func(name string) *unstructured.Unstructured {
		return object("Queue", name, map[string]any{
			"limits": []any{map[string]any{"name": "items per person", "key": "entry.fields.owner", "max": int64(1)}},
		})
	}
	statusPatch := func(c client.Client, obj *unstructured.Unstructured, status string) error {
		return c.Status().Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"status":`+status+`}`)))
	}
	refused := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		require.Contains(t, err.Error(), "ValidatingAdmissionPolicy 'muster-procedures'")
		require.NotContains(t, err.Error(), "resulted in error", "the policy failed to evaluate instead of deciding")
	}

	// The policy is enforced once the API server has loaded it.
	require.Eventually(t, func() bool {
		err := as(policyTestStranger).Create(ctx, procedure("probe"))
		return err != nil && strings.Contains(err.Error(), "muster-procedures")
	}, 30*time.Second, 100*time.Millisecond, "the policy is never enforced")

	flux, muster, runWriter, stranger := as(policyTestFlux), as(policyTestMuster), as(policyTestRunWriter), as(policyTestStranger)
	kept := procedure("kept")

	t.Run("Flux writes a Procedure", func(t *testing.T) {
		require.NoError(t, flux.Create(ctx, kept))
		require.NoError(t, flux.Update(ctx, kept))
	})
	t.Run("nobody else writes a Procedure", func(t *testing.T) {
		refused(t, stranger.Create(ctx, procedure("other")))
		refused(t, muster.Create(ctx, procedure("other")))
	})
	t.Run("only muster writes a Procedure's status", func(t *testing.T) {
		require.NoError(t, statusPatch(muster, kept, `{"observedGeneration":1}`))
		refused(t, statusPatch(flux, kept, `{"observedGeneration":2}`))
	})
	t.Run("Flux writes a Trigger, and only muster its status", func(t *testing.T) {
		hourly := trigger("hourly")
		require.NoError(t, flux.Create(ctx, hourly))
		require.NoError(t, flux.Update(ctx, hourly))
		refused(t, stranger.Create(ctx, trigger("other")))
		refused(t, muster.Create(ctx, trigger("other")))
		require.NoError(t, statusPatch(muster, hourly, `{"observedGeneration":1}`))
		refused(t, statusPatch(flux, hourly, `{"observedGeneration":2}`))
		require.NoError(t, as(policyTestCollector).Delete(ctx, hourly))
	})
	t.Run("Flux writes a Queue, and only muster its status", func(t *testing.T) {
		starts := queue("starts")
		require.NoError(t, flux.Create(ctx, starts))
		require.NoError(t, flux.Update(ctx, starts))
		refused(t, stranger.Create(ctx, queue("other")))
		refused(t, muster.Create(ctx, queue("other")))
		require.NoError(t, statusPatch(muster, starts, `{"ledgerVersion":0,"leased":0,"held":0}`))
		refused(t, statusPatch(flux, starts, `{"ledgerVersion":1,"leased":0,"held":1}`))
		require.NoError(t, as(policyTestCollector).Delete(ctx, starts))
	})
	t.Run("only muster writes an Observation and its status", func(t *testing.T) {
		check := observation("check")
		require.NoError(t, muster.Create(ctx, check))
		refused(t, flux.Create(ctx, observation("other")))
		refused(t, stranger.Create(ctx, observation("other")))
		require.NoError(t, statusPatch(muster, check, `{"readers":1}`))
		refused(t, statusPatch(flux, check, `{"readers":2}`))
		require.NoError(t, as(policyTestCollector).Delete(ctx, check))
	})
	t.Run("run writers and muster write runs", func(t *testing.T) {
		require.NoError(t, runWriter.Create(ctx, run("by-writer")))
		require.NoError(t, muster.Create(ctx, run("by-muster")))
		refused(t, stranger.Create(ctx, run("by-stranger")))
		refused(t, flux.Create(ctx, run("by-flux")))
	})
	t.Run("only muster writes a run's status", func(t *testing.T) {
		r := run("by-writer")
		require.NoError(t, statusPatch(muster, r, `{"state":"DONE"}`))
		refused(t, statusPatch(runWriter, r, `{"state":"STARTING"}`))
	})
	t.Run("the garbage collector deletes", func(t *testing.T) {
		refused(t, stranger.Delete(ctx, run("by-muster")))
		require.NoError(t, as(policyTestCollector).Delete(ctx, run("by-muster")))
		require.NoError(t, as(policyTestCollector).Delete(ctx, kept))
	})
}
