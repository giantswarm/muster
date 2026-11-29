package triggers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

var nonAlnum = regexp.MustCompile("[^a-z0-9]+")

func subjectHash(s v1.ProcedureRunSpec) string {
	sum := sha256.Sum256([]byte(s.Procedure + "\x00" + s.Subject))
	return hex.EncodeToString(sum[:16])
}

// Readable names match the common case. Truncation and collisions use the
// full identity's digest; equality is always checked against the immutable spec.
func runName(s v1.ProcedureRunSpec, ordinal int64, hashed bool) string {
	stem := strings.Trim(nonAlnum.ReplaceAllString(strings.ToLower(s.Procedure+"-"+s.Subject), "-"), "-")
	suffix := "-" + strconv.FormatInt(ordinal, 10)
	if hashed || len(stem)+len(suffix) > 63 {
		suffix = "-" + subjectHash(s) + suffix
		stem = strings.TrimRight(stem[:min(len(stem), 63-len(suffix))], "-")
	}
	return stem + suffix
}

type subjectHistory struct {
	open, latest   *v1.ProcedureRun
	ordinal, count int64
}

// histories includes runs created by other writers and older releases.
func histories(ctx context.Context, kube client.Client, ns, procedure string) (map[string]*subjectHistory, error) {
	var list v1.ProcedureRunList
	if err := kube.List(ctx, &list, client.InNamespace(ns), client.MatchingFields{v1.ProcedureRunProcedureField: procedure}); err != nil {
		return nil, err
	}
	bySubject := map[string]*subjectHistory{}
	for i := range list.Items {
		r := &list.Items[i]
		h := bySubject[r.Spec.Subject]
		if h == nil {
			h = &subjectHistory{}
			bySubject[r.Spec.Subject] = h
		}
		if !r.Status.Ended && (h.open == nil || r.Name < h.open.Name) {
			h.open = r
		}
		h.count++
		h.ordinal = max(h.ordinal, r.Spec.Ordinal)
		// Kubernetes creation times have second precision. Our ordinal orders
		// successors within a second; the name breaks ties for older writers.
		if h.latest == nil || r.CreationTimestamp.After(h.latest.CreationTimestamp.Time) ||
			(r.CreationTimestamp.Equal(&h.latest.CreationTimestamp) && (r.Spec.Ordinal > h.latest.Spec.Ordinal || (r.Spec.Ordinal == h.latest.Spec.Ordinal && r.Name > h.latest.Name))) {
			h.latest = r
		}
	}
	return bySubject, nil
}

func (h *subjectHistory) nextOrdinal() int64 {
	if h == nil {
		return 1
	}
	return max(h.ordinal, h.count) + 1
}

// StartRun starts one manual run. The trigger and tool share the same
// conditional create, including when they race or names normalize alike.
func StartRun(ctx context.Context, kube client.Client, ns string, spec v1.ProcedureRunSpec) (*v1.ProcedureRun, bool, error) {
	bySubject, err := histories(ctx, kube, ns, spec.Procedure)
	if err != nil {
		return nil, false, err
	}
	h := bySubject[spec.Subject]
	if h != nil && h.open != nil {
		return h.open, false, nil
	}
	spec.Ordinal = h.nextOrdinal()
	return createRun(ctx, kube, ns, spec, nil)
}

// Read the Procedure's runs once per batch, even for many trigger subjects.
func (c *Controller) startBatch(ctx context.Context, ns, procedure string, subjects []subject) error {
	if len(subjects) == 0 {
		return nil
	}
	bySubject, err := histories(ctx, c.client, ns, procedure)
	if err != nil {
		return err
	}
	for _, entry := range subjects {
		s := entry.spec
		h := bySubject[s.Subject]
		if h != nil && (h.open != nil || h.latest.Spec.Version == s.Version) {
			continue
		}
		s.Ordinal = h.nextOrdinal()
		run, created, err := createRun(ctx, c.client, ns, s, c.fence.Check)
		if err != nil {
			return err
		}
		if created {
			c.started.Add(ctx, 1)
		}
		bySubject[s.Subject] = &subjectHistory{open: run}
	}
	return nil
}

// The API server serializes concurrent starters at the conditional Create.
func createRun(ctx context.Context, kube client.Client, namespace string, s v1.ProcedureRunSpec, check func() error) (*v1.ProcedureRun, bool, error) {
	r := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: runName(s, s.Ordinal, false)}, Spec: s}
	for {
		if check != nil {
			if err := check(); err != nil {
				return nil, false, err
			}
		}
		err := kube.Create(ctx, r)
		if err == nil {
			return r, true, nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return nil, false, err
		}
		var other v1.ProcedureRun
		if err := kube.Get(ctx, client.ObjectKeyFromObject(r), &other); err != nil {
			return nil, false, err
		}
		if other.Spec.Procedure == s.Procedure && other.Spec.Subject == s.Subject {
			return &other, false, nil
		}
		fallback := runName(s, s.Ordinal, true)
		if fallback == r.Name {
			return nil, false, fmt.Errorf("run name %q belongs to another subject", r.Name)
		}
		r.Name = fallback
	}
}
