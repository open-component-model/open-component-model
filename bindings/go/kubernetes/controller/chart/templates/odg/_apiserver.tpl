{{/*
The aggregated API server of Open Delivery Gear (odg-apiserver): the read-only
kubectl view of the service, scan.delivery.ocm.software/v1alpha1.

It renders with odg.enabled and odg.apiserver.enabled (default true). Every value
is read with dig, so that a release without the keys renders nothing.

  odg.enabled                            false
  odg.clusterID                          required: the cluster id the manager is configured with
  odg.service.port                       80: the port of the Service of the Open Delivery Gear service
  odg.telemetry                          {}: body of the telemetry.config entry (serviceName is set here)
  odg.apiserver.enabled                  true
  odg.apiserver.image.repository         ghcr.io/open-component-model/kubernetes/odg-apiserver
  odg.apiserver.image.tag                latest
  odg.apiserver.image.pullPolicy         IfNotPresent
  odg.apiserver.replicas                 2
  odg.apiserver.resources                {}
  odg.apiserver.ocmConfigSecretRef.name  "": existing Secret with further OCM configuration (the ODG/v1 credential)
  odg.apiserver.ocmConfigSecretRef.key   .ocmconfig
*/}}

{{/*
"true" when the aggregated API server renders.
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.enabled" -}}
{{- $odg := .Values.odg | default dict }}
{{- if and (dig "enabled" false $odg) (dig "apiserver" "enabled" true $odg) }}true{{ end }}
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
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/name: {{ include "ocm-k8s-toolkit.name" . }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: odg-apiserver
{{- end }}

{{/*
Labels that select the pods of the aggregated API server.
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ocm-k8s-toolkit.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: odg-apiserver
{{- end }}

{{/*
Name of the Secret the serving certificate of the aggregated API server is in
(written by cert-manager).
*/}}
{{- define "ocm-k8s-toolkit.odgApiserver.certSecret" -}}
{{- include "ocm-k8s-toolkit.resourceName" (dict "suffix" "odg-apiserver-cert" "context" .) }}
{{- end }}
