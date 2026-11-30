package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	authv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// RunTools serves incoming core tool requests on every replica. The leader
// observes the resource writes through its existing ProcedureRun informer.
type RunTools struct {
	kube      client.Client
	namespace string
	caller    func(context.Context) (client.Client, string)
	clock     clock.PassiveClock
}

func NewRunTools(kube client.Client, namespace string, caller func(context.Context) (client.Client, string), clk clock.PassiveClock) *RunTools {
	return &RunTools{kube: kube, namespace: namespace, caller: caller, clock: clk}
}

// authorize admits an organization principal for its own namespace's runs:
// the principal the controller acts as there (isOrganizationPrincipal).
func (p *RunTools) authorize(ctx context.Context, verb, ns, name string) error {
	if principal, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		if isOrganizationPrincipal(principal, ns) {
			return nil
		}
		return fmt.Errorf("principal may not %s procedure runs in namespace %q", verb, ns)
	}
	// muster calling as itself (a run's observe of muster.list_runs) reads
	// the runs of its own namespace, and nothing more.
	if api.IsMusterCaller(ctx) && verb == "list" && ns == p.namespace {
		return nil
	}
	kube, msg := p.caller(ctx)
	if msg != "" {
		return errors.New(msg)
	}
	review := authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authv1.ResourceAttributes{
		Namespace: ns, Verb: verb, Group: v1.GroupVersion.Group, Resource: "procedureruns", Name: name,
	}}}
	if err := kube.Create(ctx, &review); err != nil {
		return fmt.Errorf("check %s on procedure runs in namespace %q: %w", verb, ns, err)
	}
	if !review.Status.Allowed || review.Status.Denied {
		return fmt.Errorf("permission denied to %s procedure runs in namespace %q", verb, ns)
	}
	return nil
}

func stringArg(args map[string]any, key string, required bool) (string, error) {
	v, ok := args[key]
	if !ok && !required {
		return "", nil
	}
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%s must be a non-empty string", key)
	}
	return s, nil
}

func (p *RunTools) ExecuteTool(ctx context.Context, tool string, args map[string]any) (*api.CallToolResult, error) {
	data, err := p.execute(ctx, tool, args)
	if err != nil {
		return nil, err
	}
	return &api.CallToolResult{Content: []any{data}, StructuredContent: data}, nil
}

func (p *RunTools) execute(ctx context.Context, tool string, args map[string]any) (any, error) {
	ns, err := stringArg(args, "namespace", false)
	if err != nil {
		return nil, err
	}
	if ns == "" {
		// A principal lists and starts runs in its organization's
		// namespace. muster calling as itself, whose runs act as muster
		// only in its own namespace, and a person's call default to
		// muster's.
		ns = p.namespace
		if principal, ok := api.OrganizationPrincipalFromContext(ctx); ok {
			ns = principal.Namespace
		}
	}
	if problems := validation.IsDNS1123Label(ns); len(problems) > 0 {
		return nil, fmt.Errorf("invalid namespace %q", ns)
	}
	var verb, name string
	switch tool {
	case api.ProcedureRunList:
		verb = "list"
	case api.ProcedureRunStart:
		verb = "create"
	case api.ProcedureRunGet, api.ProcedureRunCancel, api.ProcedureRunSignal:
		name, err = stringArg(args, "run", true)
		if err != nil {
			return nil, err
		}
		verb = "patch"
		if tool == api.ProcedureRunGet {
			verb = "get"
		}
	default:
		return nil, fmt.Errorf("unknown run tool %q", tool)
	}
	if _, principal := api.OrganizationPrincipalFromContext(ctx); principal && tool == api.ProcedureRunSignal {
		return nil, fmt.Errorf("a signal requires caller patch permission")
	}
	if err := p.authorize(ctx, verb, ns, name); err != nil {
		return nil, err
	}
	switch tool {
	case api.ProcedureRunStart:
		return p.startRun(ctx, ns, args)
	case api.ProcedureRunList:
		return p.listRuns(ctx, ns, args)
	case api.ProcedureRunGet:
		var r v1.ProcedureRun
		if err := p.kube.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &r); err != nil {
			return nil, err
		}
		return explainRun(&r), nil
	default:
		return p.changeRun(ctx, tool, client.ObjectKey{Namespace: ns, Name: name}, args)
	}
}

func (p *RunTools) startRun(ctx context.Context, ns string, args map[string]any) (any, error) {
	procedure, err := stringArg(args, "procedure", true)
	if err != nil {
		return nil, err
	}
	subject, err := stringArg(args, "subject", true)
	if err != nil {
		return nil, err
	}
	if problems := validation.IsDNS1123Subdomain(procedure); len(problems) > 0 {
		return nil, fmt.Errorf("invalid procedure name %q", procedure)
	}
	spec := v1.ProcedureRunSpec{Procedure: procedure, Subject: subject}
	if value, ok := args["args"]; ok {
		inputs, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("args must be a JSON object")
		}
		raw, err := json.Marshal(inputs)
		if err != nil {
			return nil, fmt.Errorf("encode run arguments: %w", err)
		}
		spec.Args = &apiextensionsv1.JSON{Raw: raw}
	}
	r, created, err := triggers.StartRun(ctx, p.kube, ns, spec, p.clock.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"run": r.Name, "uid": r.UID, "created": created}, nil
}

func (p *RunTools) changeRun(ctx context.Context, tool string, key client.ObjectKey, args map[string]any) (any, error) {
	// A retry re-reads both status and metadata so it cannot overwrite a
	// different signal, a controller checkpoint or an intervening end.
	var uid string
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var run v1.ProcedureRun
		if err := p.kube.Get(ctx, key, &run); err != nil {
			return err
		}
		if uid != "" && uid != string(run.UID) {
			return fmt.Errorf("run was replaced")
		}
		uid = string(run.UID)
		if tool == api.ProcedureRunSignal {
			name, err := stringArg(args, "name", true)
			if err != nil {
				return err
			}
			value, ok := args["value"]
			if !ok {
				return fmt.Errorf("signal requires a value")
			}
			status, err := engine.Signal(engineRun(&run), name, value, p.clock.Now())
			if err != nil {
				return err
			}
			run.Status = status
			return p.kube.Status().Update(ctx, &run)
		}
		reason, err := stringArg(args, "reason", true)
		if err != nil {
			return err
		}
		if existing := run.Annotations[CancelAnnotation]; existing != "" {
			if existing == reason {
				return nil
			}
			return fmt.Errorf("cancellation already requested")
		}
		if run.Status.Ended {
			return fmt.Errorf("run has ended")
		}
		patch := client.MergeFromWithOptions(run.DeepCopy(), client.MergeFromWithOptimisticLock{})
		if run.Annotations == nil {
			run.Annotations = map[string]string{}
		}
		run.Annotations[CancelAnnotation] = reason
		return p.kube.Patch(ctx, &run, patch)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"run": key.Name, "uid": uid}, nil
}
