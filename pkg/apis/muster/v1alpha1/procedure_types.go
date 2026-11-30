package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The kinds of durable definitions and their runs. Code that names the kinds
// (the controller, its RBAC, the admission policy, the test harness) takes
// them from here, so a rename touches this file and the type names.
const (
	// KindProcedure is the kind of a durable definition.
	KindProcedure = "Procedure"
	// KindProcedureRun is the kind of one run of a Procedure.
	KindProcedureRun = "ProcedureRun"
	// ResourceProcedures and ResourceProcedureRuns are their plural resources.
	ResourceProcedures    = "procedures"
	ResourceProcedureRuns = "procedureruns"
)

// ProcedureMode says whether a Procedure's runs act or only record what they
// would do.
// +kubebuilder:validation:Enum=live;dryRun
type ProcedureMode string

const (
	// ProcedureModeLive makes every call.
	ProcedureModeLive ProcedureMode = "live"
	// ProcedureModeDryRun makes the calls to read-only tools and holds every
	// other call: it is recorded, not made.
	ProcedureModeDryRun ProcedureMode = "dryRun"
)

// ProcedureSpec is a durable process: states, the steps each state runs and
// the transitions between them. Unlike a Workflow, which runs inside one tool
// call, a Procedure's run is a resource of its own that outlives the process
// driving it, waits for days and resumes after restarts.
//
// +kubebuilder:validation:XValidation:rule="self.start in self.states",message="start must name a state"
// +kubebuilder:validation:XValidation:rule="!has(self.escalate) || self.escalate in self.states",message="escalate must name a state"
type ProcedureSpec struct {
	// Observe names read-only sources available in every state.
	Observe map[string]ProcedureSource `json:"observe,omitempty"`
	// Let binds names to constants or CEL templates.
	// +kubebuilder:validation:XPreserveUnknownFields
	Let *apiextensionsv1.JSON `json:"let,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	Always []ProcedureTransition `json:"always,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	Ensure []ProcedureStep `json:"ensure,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	OnCancel []ProcedureStep `json:"onCancel,omitempty"`
	// Description says what the procedure is for.
	Description string `json:"description,omitempty"`

	// Mode is live or dryRun. A run keeps the mode of the revision it
	// started on.
	// +kubebuilder:default=dryRun
	Mode ProcedureMode `json:"mode,omitempty"`

	// Start is the state a run starts in.
	// +kubebuilder:validation:MinLength=1
	Start string `json:"start"`

	// Escalate is the state a run moves to when a wait's deadline passes
	// with atDeadline: escalate.
	Escalate string `json:"escalate,omitempty"`

	// States are the procedure's states by name.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=256
	States map[string]ProcedureState `json:"states"`

	// Migrate moves the open runs of older revisions onto this one. Without
	// it, a run stays on the revision it started on until it ends.
	Migrate []ProcedureMigration `json:"migrate,omitempty"`
}

// ProcedureSource is a namespaced tool and its parameter templates.
type ProcedureSource struct {
	Tool string `json:"tool"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Args *apiextensionsv1.JSON `json:"args,omitempty"`
}

// ProcedureClassRule classifies a tool response using result and error.
type ProcedureClassRule struct {
	When   string `json:"when"`
	Reason string `json:"reason,omitempty"`
}

// ProcedureState is one state of a Procedure.
type ProcedureState struct {
	// Attempts is a positive limit or {max, onExhausted}.
	// +kubebuilder:validation:XPreserveUnknownFields
	Attempts *apiextensionsv1.JSON `json:"attempts,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	Always []ProcedureTransition `json:"always,omitempty"`
	// +kubebuilder:validation:MaxItems=256
	Ensure []ProcedureStep `json:"ensure,omitempty"`
	// Steps run in order when a run enters the state.
	// +kubebuilder:validation:MaxItems=256
	Steps []ProcedureStep `json:"steps,omitempty"`

	// Transitions are checked in order once the steps are done; the first
	// whose when holds fires. A state without transitions that holds no
	// end moves to the escalate state.
	// +kubebuilder:validation:MaxItems=256
	Transitions []ProcedureTransition `json:"transitions,omitempty"`
}

// waitUntil, deadline and atDeadline take a string or an object, so they have
// no schema type, and an API server's CEL rules can't read a field without
// one. Admission therefore checks only that the typed operations are not
// combined; muster's compiler refuses a step without exactly one operation,
// and a waitUntil step without deadline and atDeadline, as
// DefinitionRefused.

// ProcedureStep describes one operation and the expressions that select its inputs.
//
// +kubebuilder:validation:AtMostOneOf=call;ask;decide;start;run;admit;release
type ProcedureStep struct {
	If       string                        `json:"if,omitempty"`
	ForEach  string                        `json:"forEach,omitempty"`
	As       string                        `json:"as,omitempty"`
	Classify map[string]ProcedureClassRule `json:"classify,omitempty"`
	Key      string                        `json:"key,omitempty"`
	Timeout  string                        `json:"timeout,omitempty"`

	// Ask addresses Question with Options to a person or team.
	Ask      string   `json:"ask,omitempty"`
	Question string   `json:"question,omitempty"`
	Options  []string `json:"options,omitempty"`
	Default  string   `json:"default,omitempty"`
	// Reversible: false forbids a Default on an irreversible choice.
	Reversible *bool  `json:"reversible,omitempty"`
	EscalateTo string `json:"escalateTo,omitempty"`

	// Decide names a decision point whose Rule selects the answer.
	Decide string `json:"decide,omitempty"`
	// Type is choice, yesno or score.
	Type string `json:"type,omitempty"`
	// Mode is rule, or shadow to also record the Shadow expression's answer.
	Mode   string `json:"mode,omitempty"`
	Rule   string `json:"rule,omitempty"`
	Shadow string `json:"shadow,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Inputs *apiextensionsv1.JSON `json:"inputs,omitempty"`

	// Start returns a handle that Follow reads and Cancel releases.
	Start  string `json:"start,omitempty"`
	Follow string `json:"follow,omitempty"`
	Cancel string `json:"cancel,omitempty"`
	// MaxSilence bounds the age of the heartbeatAt Follow reports.
	MaxSilence string `json:"maxSilence,omitempty"`

	// Run starts a child Procedure with Subject for each distinct element.
	Run     string `json:"run,omitempty"`
	Subject string `json:"subject,omitempty"`

	// Admit requests a lease in this Queue of the run's namespace with
	// Class and Fields; Release returns it.
	Admit   string `json:"admit,omitempty"`
	Release string `json:"release,omitempty"`
	Class   string `json:"class,omitempty"`
	// Fields are the run's admission fields, the dimensions a Queue's
	// limits and order read, rendered each time the run reaches admission.
	// +kubebuilder:validation:XPreserveUnknownFields
	Fields *apiextensionsv1.JSON `json:"fields,omitempty"`

	// ID names the step; later expressions read its answer by it.
	// +kubebuilder:validation:Pattern=`^[a-zA-Z_][a-zA-Z0-9_]*$`
	ID string `json:"id,omitempty"`

	// Call is the tool the step calls, as <MCPServer>.<tool>.
	// +kubebuilder:validation:Pattern=`^[^.]+\..+$`
	Call string `json:"call,omitempty"`

	// Args are the arguments of the call or observation. A string value
	// "${ <expression> }" is replaced by the expression's value; ${ … }
	// inside a longer string is replaced by its text.
	// +kubebuilder:validation:XPreserveUnknownFields
	Args *apiextensionsv1.JSON `json:"args,omitempty"`

	// DryRun is a CEL expression giving the result a dry run assumes when this
	// step's write is held. Without it, the result is unknown.
	DryRun string `json:"dryRun,omitempty"`

	// ReadOnly is forbidden in definitions: readOnlyHint comes from the tool's
	// server. The field stays in the schema so muster can explain the refusal.
	ReadOnly *bool `json:"readOnly,omitempty"`

	// WaitUntil is a CEL condition the step waits for, or a map of named
	// conditions that must all hold.
	// +kubebuilder:validation:XPreserveUnknownFields
	WaitUntil *apiextensionsv1.JSON `json:"waitUntil,omitempty"`

	// Party names the person or team a wait waits for.
	Party string `json:"party,omitempty"`

	// Observe is the read-only tool a waitUntil step polls, as
	// <MCPServer>.<tool>. It is polled when the wait begins and then as
	// often as its answer's _meta.nextPollMs asks.
	// +kubebuilder:validation:Pattern=`^[^.]+\..+$`
	Observe string `json:"observe,omitempty"`

	// Deadline is how long the wait may last, from when it began: a
	// duration such as 30m, 1h or 1d, or for a wait an estimate from
	// earlier runs: {quantile, times, atLeast}.
	// +kubebuilder:validation:XPreserveUnknownFields
	Deadline *apiextensionsv1.JSON `json:"deadline,omitempty"`

	// AtDeadline is what the run does when the deadline passes and one more
	// observation still doesn't satisfy the condition: pass, re-observe,
	// escalate, a state's name, {to: <state>}, {end: <outcome>} or
	// {default: <CEL>}. An ask takes default or escalate.
	// +kubebuilder:validation:XPreserveUnknownFields
	AtDeadline *apiextensionsv1.JSON `json:"atDeadline,omitempty"`
}

// ProcedureTransition moves a run on once a state's steps are done.
//
// +kubebuilder:validation:ExactlyOneOf=to;end;cancel
type ProcedureTransition struct {
	In     []string `json:"in,omitempty"`
	NotIn  []string `json:"notIn,omitempty"`
	Cancel string   `json:"cancel,omitempty"`
	// When is a CEL condition; empty always holds.
	When string `json:"when,omitempty"`
	// To is the state to move to.
	To string `json:"to,omitempty"`
	// End ends the run with this outcome.
	End string `json:"end,omitempty"`
}

// ProcedureMigration maps the states of an older revision onto this one.
// It must name every state an open run of that revision is in, or the
// revision is refused as a whole.
type ProcedureMigration struct {
	// FromGeneration is the older revision whose open runs move.
	// +kubebuilder:validation:Minimum=1
	FromGeneration int64 `json:"fromGeneration"`
	// States maps a state of that revision to a state of this one.
	States map[string]string `json:"states"`
}

// ProcedureRevisionStatus is a revision some open run uses.
type ProcedureRevisionStatus struct {
	// Generation is the revision: the Procedure's metadata.generation when
	// it was applied.
	Generation int64 `json:"generation"`
	// OpenRuns is how many runs that have not ended use it.
	OpenRuns int `json:"openRuns"`
}

// ProcedureStatus says which revision new runs get and which are in use.
type ProcedureStatus struct {
	// ObservedGeneration is the generation muster last checked.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// CurrentRevision is the last accepted generation: new runs start on
	// it. A refused generation leaves it unchanged.
	CurrentRevision int64 `json:"currentRevision,omitempty"`
	// Revisions lists the current revision and every older one an open
	// run still uses, oldest first.
	Revisions []ProcedureRevisionStatus `json:"revisions,omitempty"`
	// Conditions: Accepted, DefinitionRefused, MigrationRefused.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=proc
// +kubebuilder:printcolumn:name="Mode",type="string",JSONPath=".spec.mode"
// +kubebuilder:printcolumn:name="Revision",type="integer",JSONPath=".status.currentRevision"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Procedure is a durable definition whose runs are ProcedureRuns.
type Procedure struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ProcedureSpec   `json:"spec,omitempty"`
	Status ProcedureStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ProcedureList is a list of Procedures.
type ProcedureList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Procedure `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Procedure{}, &ProcedureList{})
}
