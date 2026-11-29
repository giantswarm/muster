package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// QueueSpec controls admission within one namespace. Order expressions sort
// ascending, then the oldest request wins, then the run name.
type QueueSpec struct {
	Description string       `json:"description,omitempty"`
	Order       []string     `json:"order,omitempty"`
	Limits      []QueueLimit `json:"limits,omitempty"`
	Gates       []QueueGate  `json:"gates,omitempty"`
	Bypass      []string     `json:"bypass,omitempty"`
}

type QueueLimit struct {
	Name     string `json:"name"`
	Key      string `json:"key"`
	Distinct string `json:"distinct,omitempty"`
	// A null or omitted maximum disables the limit.
	// +nullable
	// +kubebuilder:validation:Minimum=0
	Max               *int   `json:"max,omitempty"`
	ReserveUntilEnded string `json:"reserveUntilEnded,omitempty"`
}

// QueueGate either tests a read-only observation or decides from the ledger.
// +kubebuilder:validation:XValidation:rule="has(self.tool) != has(self.decide)",message="choose a tool or a decision"
// +kubebuilder:validation:XValidation:rule="!has(self.tool) || (has(self.pass) && has(self.maxAge))",message="tool gates need pass and maxAge"
// +kubebuilder:validation:XValidation:rule="!has(self.decide) || has(self.rule)",message="decision gates need a rule"
type QueueGate struct {
	Name string `json:"name"`
	Tool string `json:"tool,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Args      *apiextensionsv1.JSON `json:"args,omitempty"`
	Pass      string                `json:"pass,omitempty"`
	Reason    string                `json:"reason"`
	MaxAge    string                `json:"maxAge,omitempty"`
	AppliesTo []string              `json:"appliesTo,omitempty"`
	Decide    string                `json:"decide,omitempty"`
	// +kubebuilder:validation:Enum=yesno
	Type string `json:"type,omitempty"`
	// +kubebuilder:validation:Enum=rule
	Mode string `json:"mode,omitempty"`
	Rule string `json:"rule,omitempty"`
}

// QueueEntry identifies an incarnation of a run. Fields are frozen at grant.
type QueueEntry struct {
	Run string `json:"run"`
	UID string `json:"uid"`
	// Version changes only when the rendered admission inputs change.
	Version int64 `json:"version,omitempty"`
	// InputError explains why this candidate has no usable fields yet.
	InputError string `json:"inputError,omitempty"`
	Class      string `json:"class,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Fields *apiextensionsv1.JSON `json:"fields,omitempty"`
	Since  metav1.Time           `json:"since"`
}

// QueueLease freezes the inputs and tool readings that granted this request.
type QueueLease struct {
	QueueEntry `json:",inline"`
	Inputs     *QueueInputs       `json:"inputs,omitempty"`
	Readings   []QueueGateReading `json:"readings,omitempty"`
}

// QueueGateReading is the tool evidence delivered with a committed grant.
type QueueGateReading struct {
	Gate      string `json:"gate"`
	Tool      string `json:"tool"`
	Principal string `json:"principal,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Answer *apiextensionsv1.JSON `json:"answer,omitempty"`
}

type QueueReservation struct {
	Limit     string `json:"limit"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	Procedure string `json:"procedure"`
	// OwnerUID binds a reservation to the matching run once it exists.
	OwnerUID string      `json:"ownerUID,omitempty"`
	Since    metav1.Time `json:"since"`
}

type QueueInputs struct {
	Entry  int64             `json:"entry"`
	Queue  int64             `json:"queue"`
	Ledger int64             `json:"ledger"`
	Gates  map[string]string `json:"gates,omitempty"`
}

type QueueHold struct {
	Limit  string      `json:"limit,omitempty"`
	Gate   string      `json:"gate,omitempty"`
	Reason string      `json:"reason"`
	Since  metav1.Time `json:"since"`
	Inputs QueueInputs `json:"inputs"`
}

// RunAdmission is the run's request and its most recently observed decision.
type RunAdmission struct {
	Queue      string `json:"queue"`
	QueueEntry `json:",inline"`
	Inputs     *QueueInputs `json:"inputs,omitempty"`
	Admitted   bool         `json:"admitted"`
	Released   bool         `json:"released,omitempty"`
	Hold       *QueueHold   `json:"hold,omitempty"`
}

type QueueStatus struct {
	// ObservedGeneration is the Queue generation evaluated for this status.
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	LedgerVersion      int64              `json:"ledgerVersion"`
	Leased             int                `json:"leased"`
	Held               int                `json:"held"`
	Leases             []QueueLease       `json:"leases,omitempty"`
	Reservations       []QueueReservation `json:"reservations,omitempty"`
	Waiting            []string           `json:"waiting,omitempty"`
	// Holds are keyed by run UID, so a replacement never inherits a decision.
	Holds map[string]QueueHold `json:"holds,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Leased",type="integer",JSONPath=".status.leased"
// +kubebuilder:printcolumn:name="Held",type="integer",JSONPath=".status.held"

// Queue holds the admission policy and the authoritative lease ledger.
type Queue struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              QueueSpec   `json:"spec"`
	Status            QueueStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

type QueueList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Queue `json:"items"`
}

func init() { SchemeBuilder.Register(&Queue{}, &QueueList{}) }
