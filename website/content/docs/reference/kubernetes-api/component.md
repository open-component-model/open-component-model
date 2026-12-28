---
title: Component
description: "API reference for the Component custom resource (delivery.ocm.software/v1alpha1): spec, status, conditions, and configuration options."
weight: 2
toc: false
aliases:
  - /docs/reference/kubernetes-api/component/
---

A **Component** represents an OCM component version to be tracked by the controller.
It references a `Repository` object and specifies a version selector (`spec.version`) to
choose which component version to reconcile.

---

## API Specification

{{< schema-renderer url="/schemas/kubernetes/controller/delivery.ocm.software_components.yaml" >}}
