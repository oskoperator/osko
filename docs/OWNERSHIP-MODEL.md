# OSKO Ownership Model

This document describes the Kubernetes ownership model implemented in OSKO for proper resource lifecycle management and cascading deletion behavior.

## Overview

OSKO implements a proper Kubernetes ownership model that distinguishes between **owned resources** (which are deleted when the owner is deleted) and **referenced resources** (which are shared infrastructure and preserved across SLO deletions).

## Problem Statement

The original design had unclear ownership semantics:
- No clear distinction between SLO-specific resources and shared infrastructure
- Potential resource leaks when SLOs were deleted
- Inconsistent cascading deletion behavior
- Risk of accidentally deleting shared resources

## Ownership Model

### Owned Resources (Cascading Deletion)

When an SLO is created, it **owns** these resources via `OwnerReferences`:

| Resource | Condition | Purpose |
|----------|-----------|---------|
| `SLI` | When using `spec.indicator` (inline SLI) | SLO-specific service level indicator |
| `PrometheusRule` | Always created | SLO monitoring rules |
| `MimirRule` | Always created | Mimir-specific rules |
| `AlertmanagerConfig` of Prometheus Operator | With magic alerting and alert policies | Routes and receivers of the SLO's alerts |

### Referenced Resources (Preserved)

These resources are **referenced** but **not owned** by SLOs:

| Resource | Reference Method | Reason |
|----------|------------------|--------|
| `Datasource` | `osko.dev/datasourceRef` annotation | Shared infrastructure |
| `SLI` | When using `spec.indicatorRef` | May be shared by multiple SLOs |
| `AlertPolicy` | Direct reference | Shared alerting policies |
| `AlertCondition` | Direct reference | Reusable alert conditions |
| `AlertNotificationTarget` | Direct reference | Shared notification channels |

## Resource Lifecycle

### Creation Flow

```mermaid
flowchart TD
    A[SLO Created] --> B{Has spec.indicator?}
    B -->|Yes| C[Create & Own Inline SLI]
    B -->|No| D[Reference Existing SLI]

    A --> E[Create & Own PrometheusRule]
    A --> F[Create & Own MimirRule]

    A --> J[Add SLO Finalizer]

    style C fill:#ffa726
    style E fill:#ffa726
    style F fill:#ffa726
    style D fill:#4ecdc4
```

### Deletion Flow

```mermaid
flowchart TD
    A[SLO Deleted] --> B[Finalizer Present?]
    B -->|Yes| C[Delete MimirRule]
    C --> W[Wait until its finalizer has cleaned up Mimir]
    W --> D[Remove Finalizer]
    D --> E[Kubernetes GC Deletes Owned Resources]

    B -->|No| E

    E --> F[PrometheusRule Deleted]
    E --> H[Inline SLI Deleted]

    E --> J[Referenced Resources Preserved]
    J --> K[Shared Datasource Remains]
    J --> L[Referenced SLI Remains]

    style F fill:#ff6b6b
    style H fill:#ff6b6b
    style K fill:#4ecdc4
    style L fill:#4ecdc4
```

An SLO stays in `Terminating` until its rules are gone from Mimir, so if Mimir is
unreachable the SLO waits for it. The `MimirRule` events name the failing group.

`MimirRule.status.pushedGroups` records every rule group that may exist in Mimir,
with its address and tenant. It is written before a push, and cleanup deletes
exactly that list, so it needs neither the `PrometheusRule` nor the `Datasource`.

When a `Datasource` changes its address or tenant, or an SLO switches to another
one, the rules are pushed to the new place first and then removed from the old
one. If the old address no longer answers, its groups stay in `pushedGroups` and
the removal is retried every minute.

### The Alertmanager configuration

A tenant's Alertmanager configuration belongs to the tenant, not to an SLO. Its one
writer is an `AlertManagerConfig`, whose `status.pushedTo` records where it last wrote.
When its Datasource moves to another tenant, the configuration moves along; when the
object is deleted, so is the configuration, unless another writer takes over. Deleting an SLO only removes its routes. See
[Alertmanager configs](alertmanager-configs.md).

If Mimir is gone for good, release the SLO by removing the finalizer. Any rules
left in Mimir then have to be deleted by hand:

```bash
kubectl patch mimirrule my-slo --type=merge -p '{"metadata":{"finalizers":null}}'
```

### Rule group names in Mimir

Groups are stored in the Mimir namespace `osko` as `<namespace>_<slo>_recording`
and `<namespace>_<slo>_alert`. Releases up to 0.0.22 left out the Kubernetes
namespace; the operator pushes the new names and deletes the old ones on its first
reconcile after the upgrade. Rolling back to such a release leaves the new names
behind in Mimir.

## Implementation Details

### SLO Controller Changes

The SLO controller now implements:

1. **Finalizer Management**: Adds `finalizer.slo.osko.dev` to ensure proper cleanup
2. **Inline SLI Creation**: Creates and owns SLI resources when `spec.indicator` is used
3. **Owner Reference Setting**: Properly sets owner references on created resources
4. **AlertManagerConfig Removal**: Deletes the per-SLO objects that releases up to 0.0.24 created

```go
// Example owner reference setting
if err := controllerutil.SetOwnerReference(slo, prometheusRule, r.Scheme); err != nil {
    return err
}
```

### RBAC Requirements

The SLO controller requires these additional permissions:

```yaml
# SLI management for inline SLIs
- apiGroups: ["openslo.com"]
  resources: ["slis"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]

# AlertManagerConfig management
- apiGroups: ["osko.dev"]
  resources: ["alertmanagerconfigs"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]

# Finalizer management
- apiGroups: ["openslo.com"]
  resources: ["slos/finalizers"]
  verbs: ["update"]
```

## Usage Patterns

### Pattern 1: SLO with Shared SLI

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: my-slo
  annotations:
    osko.dev/datasourceRef: "shared-datasource"
spec:
  indicatorRef: "shared-http-sli"  # References existing SLI
  # ... rest of spec
```

**Ownership**: SLO owns PrometheusRule, MimirRule. Does NOT own the referenced SLI.

### Pattern 2: SLO with Inline SLI

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: my-slo
  annotations:
    osko.dev/datasourceRef: "shared-datasource"
spec:
  indicator:  # Inline SLI definition
    metadata:
      name: my-specific-sli
    spec:
      # ... SLI spec
```

**Ownership**: SLO owns PrometheusRule, MimirRule, and the created SLI.

### Pattern 3: SLO with Magic Alerting

```yaml
apiVersion: openslo.com/v1
kind: SLO
metadata:
  name: my-slo
  annotations:
    osko.dev/datasourceRef: "shared-datasource"
    osko.dev/magicAlerting: "true"
spec:
  # ... rest of spec
```

**Ownership**: SLO owns PrometheusRule and MimirRule, which now include burn-rate alerts. With alert policies it also owns an AlertmanagerConfig that routes them.

## Best Practices

### Resource Organization

1. **Shared Infrastructure**: Create Datasources separately and reference them
2. **Reusable SLIs**: Create SLI resources separately if used by multiple SLOs
3. **SLO-Specific SLIs**: Use inline SLI definitions for SLO-specific metrics
4. **Alert Management**: Enable magic alerting for the alerts, and use AlertPolicies to route them

### Naming Conventions

- Inline SLIs: `{slo-name}-sli` or use `spec.indicator.metadata.name`
- Use consistent labeling: `osko.dev/slo: {slo-name}`

### Resource Cleanup

1. **Automatic**: Owned resources are automatically deleted via Kubernetes garbage collection
2. **Manual**: Use finalizers for external system cleanup (Mimir rules, Alertmanager configuration)
3. **Verification**: Always verify cascading deletion works as expected in non-production environments

## Migration Guide

### From Previous Versions

If upgrading from a version without proper ownership:

1. **Backup**: Export all existing SLO-related resources
2. **Apply**: Deploy the new controller version
3. **Reconcile**: Existing SLOs will be reconciled and gain proper ownership
4. **Verify**: Check that owner references are set correctly

### Verification Commands

```bash
# Check SLO and its owned resources
kubectl get slo my-slo -o yaml | grep -A 10 ownerReferences

# Verify owned resources have owner references
kubectl get prometheusrule my-slo -o yaml | grep -A 5 ownerReferences
kubectl get mimirrule my-slo -o yaml | grep -A 5 ownerReferences

# Test cascading deletion (in non-production!)
kubectl delete slo my-slo
kubectl get prometheusrule,mimirrule,sli
```

## Troubleshooting

### Common Issues

1. **Resources not deleted**: Check if owner references are set correctly
2. **Shared resources deleted**: Verify you're not accidentally owning shared resources
3. **Finalizer stuck**: Check external system connectivity for cleanup

### Debug Commands

```bash
# Check finalizers on SLO
kubectl get slo my-slo -o jsonpath='{.metadata.finalizers}'

# Check owner references on owned resource
kubectl get prometheusrule my-slo -o jsonpath='{.metadata.ownerReferences}'

# Check SLO controller logs
kubectl logs -n osko-system deployment/osko-controller-manager
```

## Future Enhancements

- Support for cross-namespace resource references
- Soft deletion with retention policies
- Advanced cleanup strategies for external systems
- Ownership validation webhooks
