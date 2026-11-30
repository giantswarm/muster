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
	// DryRun forces a child of a dry run to hold writes too.
	DryRun bool `json:"dryRun,omitempty"`
	// Args are the immutable inputs, available in CEL as input.
	// +kubebuilder:validation:XPreserveUnknownFields
	Args *apiextensionsv1.JSON `json:"args,omitempty"`
	// Procedure is the name of the Procedure in the run's namespace.
	// +kubebuilder:validation:MinLength=1
	Procedure string `json:"procedure"`
	// Subject is what the run is about, for example an issue's URL.
	// Expressions read it as subject.
	// +kubebuilder:validation:MinLength=1
	Subject string `json:"subject"`
	// Ordinal is the sequence number of a triggered run for this subject.
	// +kubebuilder:validation:Minimum=1
	Ordinal int64 `json:"ordinal,omitempty"`
	// Version is the subject version at creation; two edits may restore the same value.
	Version string `json:"version,omitempty"`
	// Queue and Fields are the admission inputs supplied by a trigger: the
	// run waits in Queue with Fields, its class in fields.class, before it
	// takes its first step. An admit step's fields mean the same.
	Queue string `json:"queue,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Fields *apiextensionsv1.JSON `json:"fields,omitempty"`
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

// ProcedureWaitReading timestamps a condition input. An empty object means
// the source has not answered yet.
type ProcedureWaitReading struct {
	LastAnswerAt *metav1.Time `json:"lastAnswerAt,omitempty"`
}

// ProcedureRunWait is the wait a run is in.
type ProcedureRunWait struct {
	// Ref names an inline wait's Observation or the decision an ask waits on.
	Ref string `json:"ref,omitempty"`
	// Party is the person or team the run waits for.
	Party string `json:"party,omitempty"`
	// Unmet names the conditions of a named waitUntil that don't hold.
	Unmet []string `json:"unmet,omitempty"`
	// Readings maps unmet conditions to their observations and the time of
	// each last answer. A nil timestamp means the source has never answered.
	Readings map[string]map[string]ProcedureWaitReading `json:"readings,omitempty"`
	// UnobservedSince is when a poll this wait depends on first failed; a
	// successful poll clears it.
	UnobservedSince *metav1.Time `json:"unobservedSince,omitempty"`
	// Period keeps the duration evaluated on entry for a repeating expression deadline.
	Period string `json:"period,omitempty"`
	// Sampled is true once a deadline estimated from earlier runs is fixed.
	Sampled bool `json:"sampled,omitempty"`
	// On names the step by id, or by definition path when it has no id.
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
	Server         string      `json:"server,omitempty"`
	Listed         *bool       `json:"listed,omitempty"`
	Destructive    *bool       `json:"destructiveHint,omitempty"`
	Idempotent     *bool       `json:"idempotentHint,omitempty"`
	IdempotencyKey string      `json:"idempotencyKey,omitempty"`
	Principal      string      `json:"principal,omitempty"`
	Outcome        string      `json:"outcome,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Arguments *apiextensionsv1.JSON `json:"arguments,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	ObservationVersions *apiextensionsv1.JSON `json:"observationVersions,omitempty"`
}

// ProcedureRunDryRunStopped says where and why a run ended dryRun before
// reaching an end transition.
type ProcedureRunDryRunStopped struct {
	// State is the state in which the run stopped.
	State string `json:"state"`
	// Step is the step id (or path) at which the run stopped.
	Step string `json:"step"`
	// Why explains why the run stopped: unknown-result, start-would-follow,
	// or ask-without-default.
	Why string `json:"why"`
	// Unknown lists the names whose results were unknown, when applicable.
	Unknown []string `json:"unknown,omitempty"`
}

// ProcedureRunDryRun summarises a dry-run end of a run.
type ProcedureRunDryRun struct {
	// StoppedAt says where and why the run stopped before reaching an end.
	StoppedAt *ProcedureRunDryRunStopped `json:"stoppedAt,omitempty"`
	// WouldEnd is the end outcome the run would have reached had its held
	// writes taken effect.
	WouldEnd string `json:"wouldEnd,omitempty"`
}

// ProcedureDryRunOrigin records the state and step whose held write left a
// step result unknown during a dry run.
type ProcedureDryRunOrigin struct {
	State string `json:"state"`
	Step  string `json:"step"`
}

// ProcedureRefusal holds a call until its evaluated arguments change.
type ProcedureRefusal struct {
	Step   string      `json:"step"`
	Slot   string      `json:"slot"`
	Digest string      `json:"digest"`
	Reason string      `json:"reason"`
	Since  metav1.Time `json:"since"`
}

// ProcedureEffect checkpoints the last call for one ensure or loop element.
type ProcedureEffect struct {
	Digest  string `json:"digest"`
	Version int64  `json:"version"`
}

// ProcedureTask is a handle followed until the run leaves its state.
type ProcedureTask struct {
	ResultID string `json:"resultID,omitempty"`
	Element  *int   `json:"element,omitempty"`
	Observed bool   `json:"observed,omitempty"`
	Handle   string `json:"handle"`
	Follow   string `json:"follow"`
	Cancel   string `json:"cancel,omitempty"`
}

// ProcedurePendingCall freezes a start or ask request before its first
// delivery, so a retry replays its key and arguments to recover the handle.
type ProcedurePendingCall struct {
	// Slot is the step, or the step's element, the call belongs to.
	Slot string `json:"slot"`
	Tool string `json:"tool"`
	Key  string `json:"key"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Args *apiextensionsv1.JSON `json:"args,omitempty"`
}

// ProcedureExit checkpoints a transition while the controller releases its handles.
type ProcedureExit struct {
	To      string `json:"to,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	// LeftToFinish lists handles of started tasks without a cancel tool that
	// were left to finish when the run left.
	LeftToFinish []string `json:"leftToFinish,omitempty"`
}

// ProcedureIteration holds the ordered input and completed answers of a forEach step.
type ProcedureIteration struct {
	Index int `json:"index"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Items *apiextensionsv1.JSON `json:"items"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Answers *apiextensionsv1.JSON `json:"answers,omitempty"`
}

// ProcedureRunStatus is where a run is. muster writes it; nobody else does.
type ProcedureRunStatus struct {
	// Signals holds the latest JSON value per signal name.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:validation:XPreserveUnknownFields
	Signals *apiextensionsv1.JSON `json:"signals,omitempty"`
	// Admission is the run's queue request and its last observed decision.
	Admission *RunAdmission       `json:"admission,omitempty"`
	Iteration *ProcedureIteration `json:"iteration,omitempty"`
	// PendingCall is a start or ask request frozen before delivery.
	PendingCall  *ProcedurePendingCall `json:"pendingCall,omitempty"`
	Leaving      *ProcedureExit        `json:"leaving,omitempty"`
	CancelReason string                `json:"cancelReason,omitempty"`
	// Exhausted names the budget to reset when the escalation is resolved.
	Exhausted string                     `json:"exhausted,omitempty"`
	Refusals  []ProcedureRefusal         `json:"refusals,omitempty"`
	Effects   map[string]ProcedureEffect `json:"effects,omitempty"`
	Tasks     map[string]ProcedureTask   `json:"tasks,omitempty"`
	// Children lists the run names in creation order, by step.
	Children map[string][]string `json:"children,omitempty"`
	// ChildNames maps each child creation key to its assigned object name.
	ChildNames map[string]string `json:"childNames,omitempty"`
	// SourceKeys identifies the evaluated read associated with each stored answer.
	SourceKeys map[string]string `json:"sourceKeys,omitempty"`
	// Observations holds the last successful reading of each named source.
	// +kubebuilder:validation:XPreserveUnknownFields
	Observations *apiextensionsv1.JSON `json:"observations,omitempty"`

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

	// HeldWrites counts the writes this dry run recorded without making.
	// +optional
	HeldWrites int `json:"heldWrites"`
	// DryRun says where a dry run stopped or what outcome it would have reached.
	DryRun *ProcedureRunDryRun `json:"dryRun,omitempty"`
	// HeldUnknowns tracks step ids whose writes were held without an assumed
	// result, mapped to the state and step that produced them.
	HeldUnknowns map[string]ProcedureDryRunOrigin `json:"heldUnknowns,omitempty"`

	// HistorySeq is the sequence number of the last history row the run
	// committed.
	HistorySeq int64 `json:"historySeq,omitempty"`
	// PendingHistory holds the rows committed with this status and not yet
	// confirmed written to the history.
	PendingHistory []ProcedureRunHistoryEntry `json:"pendingHistory,omitempty"`

	// Conditions: Blocked (the run can't proceed and says why), Bug (a
	// classified bug parks the run), SourceRefused (an observation source's
	// tool is not read-only or its hint is not trusted in a dry run), and
	// Stalled (a silent heartbeat, or a wait past its deadline that can't be
	// re-observed).
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ProcedureRunProcedureField is the field selector of a Procedure's runs,
// served by the API server: the marker below makes spec.procedure selectable.
const ProcedureRunProcedureField = "spec.procedure"

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=".spec.procedure"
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
