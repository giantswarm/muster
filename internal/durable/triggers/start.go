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

// Read all runs of the Procedure once per batch. This includes runs created
// before triggers existed and runs created by another writer.
func (c *Controller) startBatch(ctx context.Context, ns, procedure string, subjects []subject) error {
	if len(subjects) == 0 {
		return nil
	}
	var list v1.ProcedureRunList
	if err := c.client.List(ctx, &list, client.InNamespace(ns), client.MatchingFields{v1.ProcedureRunProcedureField: procedure}); err != nil {
		return err
	}
	type history struct {
		open           bool
		ordinal, count int64
		latest         *v1.ProcedureRun
	}
	bySubject := map[string]*history{}
	for i := range list.Items {
		r := &list.Items[i]
		h := bySubject[r.Spec.Subject]
		if h == nil {
			h = &history{}
			bySubject[r.Spec.Subject] = h
		}
		h.open = h.open || !r.Status.Ended
		h.count++
		h.ordinal = max(h.ordinal, r.Spec.Ordinal)
		// Kubernetes creation times have second precision. Our ordinal orders
		// successors within a second; the name breaks ties for older writers.
		if h.latest == nil || r.CreationTimestamp.After(h.latest.CreationTimestamp.Time) ||
			(r.CreationTimestamp.Equal(&h.latest.CreationTimestamp) && (r.Spec.Ordinal > h.latest.Spec.Ordinal || (r.Spec.Ordinal == h.latest.Spec.Ordinal && r.Name > h.latest.Name))) {
			h.latest = r
		}
	}
	for _, entry := range subjects {
		s := entry.spec
		h := bySubject[s.Subject]
		s.Ordinal = 1
		if h != nil {
			if h.open || h.latest.Spec.Version == s.Version {
				continue
			}
			s.Ordinal = max(h.ordinal, h.count) + 1
		}
		if err := c.create(ctx, ns, s); err != nil {
			return err
		}
		bySubject[s.Subject] = &history{open: true}
	}
	return nil
}

// The API server serializes concurrent starters at the conditional Create.
func (c *Controller) create(ctx context.Context, namespace string, s v1.ProcedureRunSpec) error {
	r := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: runName(s, s.Ordinal, false)}, Spec: s}
	for {
		if err := c.fence.Check(); err != nil {
			return err
		}
		err := c.client.Create(ctx, r)
		if err == nil {
			c.started.Add(ctx, 1)
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		var other v1.ProcedureRun
		if err := c.client.Get(ctx, client.ObjectKeyFromObject(r), &other); err != nil {
			return err
		}
		if other.Spec.Procedure == s.Procedure && other.Spec.Subject == s.Subject {
			return nil
		}
		fallback := runName(s, s.Ordinal, true)
		if fallback == r.Name {
			return fmt.Errorf("run name %q belongs to another subject", r.Name)
		}
		r.Name = fallback
	}
}
