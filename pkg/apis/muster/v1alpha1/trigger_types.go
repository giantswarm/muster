package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TriggerSpec starts a run for each new subject seen in its namespace.
type TriggerSpec struct {
	Description string          `json:"description,omitempty"`
	Source      TriggerSource   `json:"source"`
	Interval    TriggerInterval `json:"interval,omitempty"`
	// Subject is a CEL expression over item.
	// +kubebuilder:validation:MinLength=1
	Subject string `json:"subject"`
	// +kubebuilder:validation:MinLength=1
	Procedure string `json:"procedure"`
	Queue     string `json:"queue,omitempty"`
	// Fields maps run dimensions to CEL expressions over item.
	Fields map[string]string `json:"fields,omitempty"`
	// +kubebuilder:validation:items:Enum=new
	Emit  []string         `json:"emit,omitempty"`
	OnGap []TriggerGapCall `json:"onGap,omitempty"`
}

// TriggerSource selects one read. Tool sources supply CEL paths over result and item.
// +kubebuilder:validation:XValidation:rule="(has(self.tool) ? 1 : 0) + (has(self.events) ? 1 : 0) + (has(self.schedule) ? 1 : 0) == 1",message="select exactly one of tool, events or schedule"
// +kubebuilder:validation:XValidation:rule="!has(self.tool) || (has(self.items) && has(self.key) && has(self.version))",message="a list tool requires items, key and version"
type TriggerSource struct {
	// +kubebuilder:validation:Pattern=`^[^.]+\..+$`
	Tool     string           `json:"tool,omitempty"`
	Events   *TriggerEvents   `json:"events,omitempty"`
	Schedule *TriggerSchedule `json:"schedule,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Args    *apiextensionsv1.JSON `json:"args,omitempty"`
	Items   string                `json:"items,omitempty"`
	Key     string                `json:"key,omitempty"`
	Version string                `json:"version,omitempty"`
	Cursor  string                `json:"cursor,omitempty"`
	Gap     string                `json:"gap,omitempty"`
}

// TriggerEvents names an MCP events/poll subscription.
type TriggerEvents struct {
	// +kubebuilder:validation:MinLength=1
	Server string `json:"server"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Arguments *apiextensionsv1.JSON `json:"arguments,omitempty"`
}

type TriggerSchedule struct {
	Cron     string `json:"cron"`
	TimeZone string `json:"timeZone"`
}

type TriggerInterval struct {
	Min string `json:"min,omitempty"`
	Max string `json:"max,omitempty"`
}

type TriggerGapCall struct {
	// +kubebuilder:validation:Pattern=`^[^.]+\..+$`
	Call string `json:"call"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Args *apiextensionsv1.JSON `json:"args,omitempty"`
}

type TriggerCondition struct {
	Type   string      `json:"type"`
	Since  metav1.Time `json:"since"`
	Reason string      `json:"reason,omitempty"`
}

// TriggerStatus checkpoints an answer only after its runs have been created.
type TriggerStatus struct {
	ObservedGeneration int64             `json:"observedGeneration,omitempty"`
	Cursor             string            `json:"cursor,omitempty"`
	Seen               map[string]string `json:"seen,omitempty"`
	LastAnswerAt       *metav1.Time      `json:"lastAnswerAt,omitempty"`
	NextPollAt         *metav1.Time      `json:"nextPollAt,omitempty"`
	Condition          *TriggerCondition `json:"condition,omitempty"`
	// GapCount gives each stretch of truncated answers its own notification keys.
	GapCount int64 `json:"gapCount,omitempty"`
	GapOpen  bool  `json:"gapOpen,omitempty"`
	// PendingGap keeps the cursor and the next call to deliver across a restart.
	PendingGap *TriggerGapDelivery `json:"pendingGap,omitempty"`
}

type TriggerGapDelivery struct {
	Cursor string `json:"cursor,omitempty"`
	Step   int    `json:"step,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Procedure",type="string",JSONPath=".spec.procedure"
// +kubebuilder:printcolumn:name="Condition",type="string",JSONPath=".status.condition.type"
// +kubebuilder:printcolumn:name="Next",type="date",JSONPath=".status.nextPollAt"
type Trigger struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TriggerSpec   `json:"spec"`
	Status            TriggerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type TriggerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Trigger `json:"items"`
}

func init() { SchemeBuilder.Register(&Trigger{}, &TriggerList{}) }
