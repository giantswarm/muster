package triggers

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

var nonAlnum = regexp.MustCompile("[^a-z0-9]+")

// StartedAtAnnotation is when muster started the run, on its own clock and to
// the nanosecond. The API server's creation timestamp has whole seconds of
// its own clock, too coarse to order runs started within one of them.
const StartedAtAnnotation = "muster.giantswarm.io/started-at"

// MarkStarted records now as the start of the run o is about to create.
func MarkStarted(o metav1.Object, now time.Time) {
	annotations := o.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[StartedAtAnnotation] = now.UTC().Format(time.RFC3339Nano)
	o.SetAnnotations(annotations)
}

// CompareRunAge orders runs oldest first: by creation second, within one by
// the start muster recorded, then by ordinal, so a subject's successor
// follows it, and by name for runs another writer created.
func CompareRunAge(a, b *v1.ProcedureRun) int {
	return cmp.Or(
		a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
		startedAt(a).Compare(startedAt(b)),
		cmp.Compare(a.Spec.Ordinal, b.Spec.Ordinal),
		cmp.Compare(a.Name, b.Name),
	)
}

// startedAt is the run's StartedAtAnnotation, zero when it has none.
func startedAt(r *v1.ProcedureRun) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, r.Annotations[StartedAtAnnotation])
	return t
}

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

func listProcedureRuns(ctx context.Context, kube client.Client, ns, procedure string) ([]v1.ProcedureRun, error) {
	var list v1.ProcedureRunList
	err := kube.List(ctx, &list, client.InNamespace(ns), client.MatchingFields{v1.ProcedureRunProcedureField: procedure})
	return list.Items, err
}

// histories includes runs created by other writers and older releases.
func histories(ctx context.Context, kube client.Client, ns, procedure string) (map[string]*subjectHistory, error) {
	runs, err := listProcedureRuns(ctx, kube, ns, procedure)
	if err != nil {
		return nil, err
	}
	bySubject := map[string]*subjectHistory{}
	for i := range runs {
		r := &runs[i]
		h := bySubject[r.Spec.Subject]
		if h == nil {
			h = &subjectHistory{}
			bySubject[r.Spec.Subject] = h
		}
		h.add(r)
	}
	return bySubject, nil
}

func (h *subjectHistory) add(r *v1.ProcedureRun) {
	if !r.Status.Ended && (h.open == nil || r.Name < h.open.Name) {
		h.open = r
	}
	h.count++
	h.ordinal = max(h.ordinal, r.Spec.Ordinal)
	if h.latest == nil || CompareRunAge(r, h.latest) > 0 {
		h.latest = r
	}
}

func (h *subjectHistory) nextOrdinal() int64 {
	if h == nil {
		return 1
	}
	return max(h.ordinal, h.count) + 1
}

// StartRun starts one manual run. The trigger and tool share the same
// conditional create, including when they race or names normalize alike.
func StartRun(ctx context.Context, kube client.Client, ns string, spec v1.ProcedureRunSpec, now time.Time) (*v1.ProcedureRun, bool, error) {
	bySubject, err := histories(ctx, kube, ns, spec.Procedure)
	if err != nil {
		return nil, false, err
	}
	h := bySubject[spec.Subject]
	if h != nil && h.open != nil {
		return h.open, false, nil
	}
	spec.Ordinal = h.nextOrdinal()
	return createRun(ctx, kube, metav1.ObjectMeta{Namespace: ns}, spec, now, nil)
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
	live := c.procedureMode(ctx, ns, procedure) == v1.ProcedureModeLive
	for _, entry := range subjects {
		s := entry.spec
		h := bySubject[s.Subject]
		if h != nil && h.open != nil {
			continue
		}
		if h != nil && h.latest.Spec.Version == s.Version {
			// Switching a Procedure to live lets each subject whose last run
			// ended in a dry run start once more, live, without a new version.
			if !live || h.latest.Status.Mode != v1.ProcedureModeDryRun {
				continue
			}
		}
		s.Ordinal = h.nextOrdinal()
		run, created, err := createRun(ctx, c.client, metav1.ObjectMeta{Namespace: ns}, s, c.clock.Now(), c.fence.Check)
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
func createRun(ctx context.Context, kube client.Client, meta metav1.ObjectMeta, s v1.ProcedureRunSpec, now time.Time, check func() error) (*v1.ProcedureRun, bool, error) {
	r := &v1.ProcedureRun{ObjectMeta: meta, Spec: s}
	r.Name = runName(s, s.Ordinal, false)
	MarkStarted(r, now)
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
			if key := meta.Annotations[childKeyAnnotation]; key != "" && !sameChild(&other, metav1.GetControllerOf(r).UID, key) {
				// Another creator won this ordinal. Re-list before selecting its successor.
				return nil, false, err
			}
			return &other, false, nil
		}
		fallback := runName(s, s.Ordinal, true)
		if fallback == r.Name {
			return nil, false, fmt.Errorf("run name %q belongs to another subject", r.Name)
		}
		r.Name = fallback
	}
}
