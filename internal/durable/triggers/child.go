package triggers

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// ParentLabel identifies a child run's parent by name, hashed above the label value limit.
const ParentLabel = "muster.giantswarm.io/parent"

const childKeyAnnotation = "muster.giantswarm.io/child-key"

// StartChild allocates an ordinal for this subject even when another parent
// is running it. Recover a previous create before considering the next ordinal.
func StartChild(ctx context.Context, kube client.Client, parent *v1.ProcedureRun, spec v1.ProcedureRunSpec, key string, now time.Time, check func() error) (*v1.ProcedureRun, error) {
	runs, err := listProcedureRuns(ctx, kube, parent.Namespace, spec.Procedure)
	if err != nil {
		return nil, err
	}
	var h subjectHistory
	for i := range runs {
		r := &runs[i]
		if r.Spec.Subject != spec.Subject {
			continue
		}
		if sameChild(r, parent.UID, key) {
			return r, nil
		}
		h.add(r)
	}
	spec.Ordinal = h.nextOrdinal()
	label := parent.Name
	if len(label) > 63 {
		label = fmt.Sprintf("%x", sha256.Sum256([]byte(label)))[:63]
	}
	owner := metav1.NewControllerRef(parent, v1.GroupVersion.WithKind(v1.KindProcedureRun))
	owner.BlockOwnerDeletion = nil
	meta := metav1.ObjectMeta{
		Namespace: parent.Namespace, OwnerReferences: []metav1.OwnerReference{*owner},
		Labels: map[string]string{ParentLabel: label}, Annotations: map[string]string{childKeyAnnotation: key},
	}
	r, _, err := createRun(ctx, kube, meta, spec, now, check)
	return r, err
}

func sameChild(r *v1.ProcedureRun, parentUID types.UID, key string) bool {
	owner := metav1.GetControllerOf(r)
	// Before readable names the creation key was the child's entire name.
	return owner != nil && owner.UID == parentUID && (r.Annotations[childKeyAnnotation] == key || r.Name == "prun-"+key)
}
