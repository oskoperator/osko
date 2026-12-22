package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AlertNotificationTargetSpec defines the desired state of AlertNotificationTarget
type AlertNotificationTargetSpec struct {
	Description Description `json:"description,omitempty"`
	Target      string      `json:"target,omitempty"`

	// PagerDuty sends the alerts to a PagerDuty service.
	PagerDuty *PagerDutyTarget `json:"pagerduty,omitempty"`
}

// PagerDutyTarget is a PagerDuty service with an Events API v2 integration.
type PagerDutyTarget struct {
	RoutingKeySecretRef SecretKeyRef `json:"routingKeySecretRef"`
}

// SecretKeyRef selects a key of a Secret in the namespace of the object using it.
type SecretKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// AlertNotificationTargetStatus defines the observed state of AlertNotificationTarget
type AlertNotificationTargetStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// AlertNotificationTarget is the Schema for the alertnotificationtargets API
type AlertNotificationTarget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AlertNotificationTargetSpec   `json:"spec,omitempty"`
	Status AlertNotificationTargetStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// AlertNotificationTargetList contains a list of AlertNotificationTarget
type AlertNotificationTargetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AlertNotificationTarget `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AlertNotificationTarget{}, &AlertNotificationTargetList{})
}
