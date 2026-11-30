package v1alpha1

import (
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ObservationSpec identifies a read in this namespace. Event cursors are
// part of an event source's identity.
type ObservationSpec struct {
	Server string `json:"server"`
	Tool   string `json:"tool,omitempty"`
	Event  string `json:"event,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	// +kubebuilder:validation:XPreserveUnknownFields
	Arguments *ext.JSON `json:"arguments,omitempty"`
}

type ObservationStatus struct {
	Readers       int               `json:"readers"`
	LastAttemptAt *metav1.Time      `json:"lastAttemptAt,omitempty"`
	LastAnswerAt  *metav1.Time      `json:"lastAnswerAt,omitempty"`
	Condition     *TriggerCondition `json:"condition,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Readers",type="integer",JSONPath=".status.readers"
// +kubebuilder:printcolumn:name="Condition",type="string",JSONPath=".status.condition.type"
// +kubebuilder:printcolumn:name="Answered",type="date",JSONPath=".status.lastAnswerAt"
type Observation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ObservationSpec   `json:"spec"`
	Status            ObservationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ObservationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Observation `json:"items"`
}

func init() { SchemeBuilder.Register(&Observation{}, &ObservationList{}) }
