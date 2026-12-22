package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type SecretRef struct {
	Name string `json:"name"`
	// Namespace must be empty or the AlertManagerConfig's own namespace.
	// References into other namespaces are rejected.
	Namespace string `json:"namespace,omitempty"`
}

// AlertManagerConfigSpec defines the desired state of AlertManagerConfig
//
// An AlertManagerConfig is the single writer of the Alertmanager configuration of
// one tenant, the one its osko.dev/datasourceRef annotation leads to.
// +kubebuilder:validation:XValidation:rule="has(self.secretRef) != has(self.alertmanagerConfigRef)",message="set exactly one of secretRef and alertmanagerConfigRef"
type AlertManagerConfigSpec struct {
	// SecretRef names a Secret whose alertmanager.yaml key holds the complete
	// configuration. OSKO pushes it unchanged.
	SecretRef *SecretRef `json:"secretRef,omitempty"`

	// AlertmanagerConfigRef names a Prometheus Operator AlertmanagerConfig in this
	// namespace. OSKO generates the configuration from it and from the alert
	// policies of the tenant's SLOs. Its route applies to every alert of the tenant.
	AlertmanagerConfigRef *AlertmanagerConfigRef `json:"alertmanagerConfigRef,omitempty"`
}

// AlertmanagerConfigRef names an AlertmanagerConfig of monitoring.coreos.com.
type AlertmanagerConfigRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// AlertmanagerLocation is a tenant whose Alertmanager configuration OSKO wrote.
type AlertmanagerLocation struct {
	Address      string `json:"address"`
	TargetTenant string `json:"targetTenant,omitempty"`
}

// AlertManagerConfigStatus defines the observed state of AlertManagerConfig
type AlertManagerConfigStatus struct {
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	LastEvaluationTime metav1.Time        `json:"lastEvaluationTime,omitempty"`
	Ready              string             `json:"ready,omitempty"`

	// PushedTo is where this object last wrote a configuration, which is what
	// cleanup removes.
	PushedTo *AlertmanagerLocation `json:"pushedTo,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=.status.ready,description="The reason for the current status of the AlertmanagerConfig resource"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=.metadata.creationTimestamp,description="The time when the AlertmanagerConfig resource was created"

// AlertManagerConfig is the Schema for the alertmanagerconfigs API
type AlertManagerConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AlertManagerConfigSpec   `json:"spec,omitempty"`
	Status AlertManagerConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AlertManagerConfigList contains a list of AlertManagerConfig
type AlertManagerConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AlertManagerConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AlertManagerConfig{}, &AlertManagerConfigList{})
}
