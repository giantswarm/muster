package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ProcedureRunSpec names the procedure and the subject a run is for. It is
// fixed when the run is created.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a run's spec cannot change"
type ProcedureRunSpec struct {
	// Procedure is the name of the Procedure in the run's namespace.
	// +kubebuilder:validation:MinLength=1
	Procedure string `json:"procedure"`
	// Subject is what the run is about, for example an issue's URL.
	// Expressions read it as subject.
	// +kubebuilder:validation:MinLength=1
	Subject string `json:"subject"`
}

// ProcedureRunRevision is the revision of its Procedure a run is pinned to.
type ProcedureRunRevision struct {
	// Generation is the Procedure's metadata.generation of that revision.
	Generation int64 `json:"generation"`
	// ProcedureUID is the Procedure's UID, so a Procedure that was deleted
	// and created again doesn't hand an old run a new revision of the same
	// number.
	ProcedureUID string `json:"procedureUID,omitempty"`
}

// ProcedureRunWait is the wait a run is in.
type ProcedureRunWait struct {
	// On is the id of the waitUntil step.
	On string `json:"on"`
	// Since is when the wait began, on muster's clock.
	Since metav1.Time `json:"since"`
	// Deadline is when the wait's deadline passes: a point in time, fixed
	// when the wait began.
	Deadline metav1.Time `json:"deadline"`
	// AtDeadline is what the run does at the deadline.
	AtDeadline string `json:"atDeadline"`
	// ObservedAt is when the observation last changed.
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
}

// ProcedureRunEscalation says why a run moved to its escalate state.
type ProcedureRunEscalation struct {
	// From is the state the run escalated from.
	From string `json:"from"`
	// Reason says why, in words; expressions read it as
	// run.escalation.reason.
	Reason string `json:"reason"`
}

// ProcedureRunHistoryEntry is a history row the run has committed and not
// yet confirmed written: muster writes the run's status first and the rows
// after, so the history holds exactly the transitions the run made.
type ProcedureRunHistoryEntry struct {
	Seq            int64       `json:"seq"`
	At             metav1.Time `json:"at"`
	Kind           string      `json:"kind"`
	State          string      `json:"state,omitempty"`
	Step           string      `json:"step,omitempty"`
	Attempt        int         `json:"attempt,omitempty"`
	Tool           string      `json:"tool,omitempty"`
	IdempotencyKey string      `json:"idempotencyKey,omitempty"`
	Principal      string      `json:"principal,omitempty"`
	Outcome        string      `json:"outcome,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Arguments *apiextensionsv1.JSON `json:"arguments,omitempty"`
}

// ProcedureRunStatus is where a run is. muster writes it; nobody else does.
type ProcedureRunStatus struct {
	// Revision is the revision of the Procedure the run is pinned to.
	Revision *ProcedureRunRevision `json:"revision,omitempty"`
	// Mode is the revision's mode the run started with.
	Mode ProcedureMode `json:"mode,omitempty"`

	// State is the state the run is in.
	State string `json:"state,omitempty"`
	// Previous is the state before it.
	Previous string `json:"previous,omitempty"`
	// Visited lists the states entered, in order.
	Visited []string `json:"visited,omitempty"`
	// Attempts counts the entries into each state.
	Attempts map[string]int `json:"attempts,omitempty"`
	// Step is the index of the next step of the current state to run.
	Step int `json:"step,omitempty"`
	// EnteredAt is when the run entered its state, on muster's clock.
	EnteredAt *metav1.Time `json:"enteredAt,omitempty"`

	// Results are the steps' answers by step id: small values only.
	// +kubebuilder:validation:XPreserveUnknownFields
	Results *apiextensionsv1.JSON `json:"results,omitempty"`
	// Wait is the wait the run is in, if any.
	Wait *ProcedureRunWait `json:"wait,omitempty"`
	// Escalation says why the run escalated, once it has.
	Escalation *ProcedureRunEscalation `json:"escalation,omitempty"`

	// Ended is true once the run has ended; Outcome is how.
	Ended   bool         `json:"ended,omitempty"`
	Outcome string       `json:"outcome,omitempty"`
	EndedAt *metav1.Time `json:"endedAt,omitempty"`

	// HistorySeq is the sequence number of the last history row the run
	// committed.
	HistorySeq int64 `json:"historySeq,omitempty"`
	// PendingHistory holds the rows committed with this status and not yet
	// confirmed written to the history.
	PendingHistory []ProcedureRunHistoryEntry `json:"pendingHistory,omitempty"`

	// Conditions: Blocked (the run can't proceed and says why).
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=prun
// +kubebuilder:printcolumn:name="Procedure",type="string",JSONPath=".spec.procedure"
// +kubebuilder:printcolumn:name="Subject",type="string",JSONPath=".spec.subject"
// +kubebuilder:printcolumn:name="State",type="string",JSONPath=".status.state"
// +kubebuilder:printcolumn:name="Outcome",type="string",JSONPath=".status.outcome"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ProcedureRun is one durable run of a Procedure for one subject.
type ProcedureRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ProcedureRunSpec   `json:"spec,omitempty"`
	Status ProcedureRunStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ProcedureRunList is a list of ProcedureRuns.
type ProcedureRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ProcedureRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ProcedureRun{}, &ProcedureRunList{})
}
