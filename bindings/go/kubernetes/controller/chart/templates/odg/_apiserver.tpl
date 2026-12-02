{{/*
The aggregated API server of Open Delivery Gear (odg-apiserver): the read-only
kubectl view of the service, scan.delivery.ocm.software/v1alpha1.

It renders with odg.enabled and odg.apiserver.enabled (default true).
*/}}

{{/*
"true" when the aggregated API server renders.
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.enabled" -}}
{{- $odg := include "ocm-k8s-toolkit.odg.values" . | fromYaml }}
{{- if and $odg.enabled $odg.apiserver.enabled }}true{{ end }}
{{- end }}

{{/*
Name of the objects of the aggregated API server.
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.name" -}}
{{- include "ocm-k8s-toolkit.resourceName" (dict "suffix" "odg-apiserver" "context" .) }}
{{- end }}

{{/*
Labels of the objects of the aggregated API server.
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.labels" -}}
{{- include "ocm-k8s-toolkit.odg.labels" (dict "component" "odg-apiserver" "context" .) }}
{{- end }}

{{/*
Labels that select the pods of the aggregated API server.
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.selectorLabels" -}}
{{- include "ocm-k8s-toolkit.odg.selectorLabels" (dict "component" "odg-apiserver" "context" .) }}
{{- end }}

{{/*
Name of the Secret the serving certificate of the aggregated API server is in
(written by cert-manager).
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.certSecret" -}}
{{- include "ocm-k8s-toolkit.resourceName" (dict "suffix" "odg-apiserver-cert" "context" .) }}
{{- end }}
