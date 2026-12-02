{{/*
Open Delivery Gear: what its templates share.

Everything renders with odg.enabled only. The templates never read .Values.odg
themselves: they read the tree of "ocm-k8s-toolkit.odg.values", which is complete
whatever the release has.
*/}}

{{/*
Defaults of the values below odg, as values.yaml documents them. They are repeated
here because a release that was installed before a key existed has none of it
(helm upgrade --reuse-values), and a template must not fail on that.
tests/odg/defaults_test.yaml pins that both places say the same.
*/}}
{{- define "ocm-k8s-toolkit.odg.defaults" -}}
enabled: false
clusterID: ""
image:
  repository: ghcr.io/open-component-model/kubernetes/odg
  tag: latest
  pullPolicy: IfNotPresent
replicas: 1
resources: {}
dispatcher:
  replicas: 1
  resources: {}
  tempVolume:
    sizeLimit: 20Gi
config: {}
scan: {}
triage: {}
telemetry: {}
extraConfigurations: []
ocmConfigSecretRef:
  name: ""
  key: .ocmconfig
service:
  port: 80
tlsSecretName: ""
migrationJob:
  enabled: true
legacyImport:
  enabled: false
  from: ""
  ocmConfigSecretRef:
    name: ""
    key: .ocmconfig
alerts:
  scanTaskStuckSeconds: 3600
  rematchWaveOverdueSeconds: 21600
  expansionLagSeconds: 900
  summaryStaleSeconds: 300
  maintenanceStaleSeconds: 900
  operationStuckSeconds: 86400
  changeFeedStaleSeconds: 900
apiserver:
  enabled: true
  image:
    repository: ghcr.io/open-component-model/kubernetes/odg-apiserver
    tag: latest
    pullPolicy: IfNotPresent
  replicas: 2
  resources: {}
  ocmConfigSecretRef:
    name: ""
    key: .ocmconfig
scanners:
  trivy:
    enabled: true
    image:
      repository: ghcr.io/open-component-model/kubernetes/odg-trivy-scanner
      tag: latest
      pullPolicy: IfNotPresent
    replicas: 1
    config:
      maxConcurrentScans: 2
    resources: {}
    cache:
      persistence:
        enabled: false
        size: 10Gi
  grype:
    enabled: false
    image:
      repository: ghcr.io/open-component-model/kubernetes/odg-grype-scanner
      tag: latest
      pullPolicy: IfNotPresent
    replicas: 1
    config:
      maxConcurrentScans: 2
    sbomFrom: ""
    resources: {}
    cache:
      persistence:
        enabled: false
        size: 10Gi
  license:
    enabled: false
    image:
      repository: ghcr.io/open-component-model/kubernetes/odg-license-scanner
      tag: latest
      pullPolicy: IfNotPresent
    replicas: 1
    config:
      maxConcurrentScans: 8
    sbomFrom: trivy
    resources: {}
  blackduck:
    enabled: false
    image:
      repository: ghcr.io/open-component-model/kubernetes/odg-blackduck-scanner
      tag: latest
      pullPolicy: IfNotPresent
    replicas: 1
    config:
      maxConcurrentScans: 4
    sbomFrom: trivy
    ocmConfigSecretRef:
      name: ""
      key: .ocmconfig
    resources: {}
  extra: []
{{- end }}

{{/*
The values below odg with every default filled in, as YAML. With odg.enabled they
are checked first, so that every template of Open Delivery Gear refuses the same
values with the same message.

  {{- $odg := include "ocm-k8s-toolkit.odg.values" . | fromYaml }}

Numbers come back as floats: use int where an integer is printed with a verb.
*/}}
{{- define "ocm-k8s-toolkit.odg.values" -}}
{{- $odg := mergeOverwrite (include "ocm-k8s-toolkit.odg.defaults" . | fromYaml) (deepCopy (.Values.odg | default dict)) }}
{{- if $odg.enabled }}
{{- include "ocm-k8s-toolkit.odg.validate" $odg }}
{{- end }}
{{- toYaml $odg }}
{{- end }}

{{/*
Refuses values the processes would refuse at startup, with their messages, so that
a release fails before a pod is replaced and not in a crash loop behind a failed
migration hook. Takes the values below odg.
*/}}
{{- define "ocm-k8s-toolkit.odg.validate" -}}
{{- $clusterID := toString .clusterID }}
{{- if not $clusterID }}
{{- fail "odg.clusterID is required when odg.enabled=true: the stable name of this cluster (one DNS label), part of the ids and tenants of its scan policies" }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$" $clusterID) }}
{{- fail (printf "invalid odg.clusterID %q: must be one DNS label (lower-case letters, digits and '-', no '.', at most 63 characters, starting and ending with a letter or digit)" $clusterID) }}
{{- end }}
{{- $config := .config }}
{{- if hasKey $config "roles" }}
{{- fail "odg.config.roles must not be set: the chart runs the roles api and scheduler in the service Deployment and the role dispatcher in the dispatcher Deployment" }}
{{- end }}
{{- $baseURL := dig "server" "baseURL" "" $config | toString }}
{{- if not $baseURL }}
{{- fail "odg.config.server.baseURL is required when odg.enabled=true: the URL under which users and API clients reach the service (server.baseURL is required for the role \"api\")" }}
{{- end }}
{{- if not (dig "database" "host" "" $config) }}
{{- fail "odg.config.database.host is required when odg.enabled=true (database.host is required)" }}
{{- end }}
{{- if not (dig "database" "name" "" $config) }}
{{- fail "odg.config.database.name is required when odg.enabled=true (database.name is required)" }}
{{- end }}
{{- if not (dig "auth" "disabled" false $config) }}
{{- $parsed := urlParse $baseURL }}
{{- if and (ne $parsed.scheme "https") (not (has $parsed.hostname (list "localhost" "127.0.0.1"))) }}
{{- fail (printf "odg.config: invalid server.baseURL %q: must be an https:// URL unless the host is localhost or 127.0.0.1 or authentication is off (auth.disabled): over http the cookies of a session lack the Secure attribute" $baseURL) }}
{{- end }}
{{- if not (dig "auth" "oidc" (list) $config) }}
{{- fail "odg.config.auth.oidc: the role \"api\" needs an OIDC provider, nobody could use the API without one (auth.disabled turns authentication off)" }}
{{- end }}
{{- if and (gt (int .replicas) 1) (not (dig "auth" "sessionKeys" (list) $config)) }}
{{- fail "odg.replicas > 1 requires odg.config.auth.sessionKeys: a process without a session key makes one up, and the replicas would not accept each other's sessions" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Labels of an object of Open Delivery Gear. Takes a dict with:
  - .component: what the object belongs to (odg, odg-dispatcher, odg-trivy-scanner, ...)
  - .context: the root context
*/}}
{{- define "ocm-k8s-toolkit.odg.labels" -}}
app.kubernetes.io/managed-by: {{ .context.Release.Service }}
app.kubernetes.io/name: {{ include "ocm-k8s-toolkit.name" .context }}
helm.sh/chart: {{ .context.Chart.Name }}-{{ .context.Chart.Version | replace "+" "_" }}
app.kubernetes.io/instance: {{ .context.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/*
Labels that select the pods of a component of Open Delivery Gear. Same dict as the
labels. They never carry control-plane: the selector of the manager must not match.
*/}}
{{- define "ocm-k8s-toolkit.odg.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ocm-k8s-toolkit.name" .context }}
app.kubernetes.io/instance: {{ .context.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{/*
Image reference of an image value ({repository, tag}).
*/}}
{{- define "ocm-k8s-toolkit.odg.image" -}}
{{ .repository }}:{{ .tag }}
{{- end }}

{{/*
Port the service and the dispatcher listen on, parsed from
odg.config.server.bindAddress (":8082" unless set).
*/}}
{{- define "ocm-k8s-toolkit.odg.port" -}}
{{- $odg := include "ocm-k8s-toolkit.odg.values" . | fromYaml }}
{{- regexFind "[0-9]+$" (dig "server" "bindAddress" ":8082" $odg.config | toString) }}
{{- end }}

{{/*
URL under which the pods of this release reach the service: its Service, over https
when the service serves a certificate (odg.tlsSecretName).
*/}}
{{- define "ocm-k8s-toolkit.odg.endpoint" -}}
{{- $odg := include "ocm-k8s-toolkit.odg.values" . | fromYaml }}
{{- printf "%s://%s:%d" (ternary "https" "http" (ne (toString $odg.tlsSecretName) "")) (include "ocm-k8s-toolkit.resourceName" (dict "suffix" "odg" "context" .)) (int $odg.service.port) }}
{{- end }}

{{/*
Pod-level security context of every pod of Open Delivery Gear: what the restricted
Pod Security Standard asks for.
*/}}
{{- define "ocm-k8s-toolkit.odg.podSecurityContext" -}}
runAsGroup: 65532
runAsNonRoot: true
runAsUser: 65532
seccompProfile:
    type: RuntimeDefault
{{- end }}

{{/*
Container-level security context of every container of Open Delivery Gear.
*/}}
{{- define "ocm-k8s-toolkit.odg.containerSecurityContext" -}}
allowPrivilegeEscalation: false
capabilities:
    drop:
        - ALL
readOnlyRootFilesystem: true
{{- end }}

{{/*
The identity of the pod in the telemetry of its process. It is the one use of the
environment: the processes are configured by OCM configuration only.
*/}}
{{- define "ocm-k8s-toolkit.odg.podEnv" -}}
- name: POD_NAMESPACE
  valueFrom:
    fieldRef:
        fieldPath: metadata.namespace
- name: POD_NAME
  valueFrom:
    fieldRef:
        fieldPath: metadata.name
- name: OTEL_RESOURCE_ATTRIBUTES
  value: k8s.namespace.name=$(POD_NAMESPACE),k8s.pod.name=$(POD_NAME)
{{- end }}

{{/*
The telemetry.config entry of a process, as YAML: odg.telemetry with the service
name of the process, which the chart sets so that the processes can be told apart.
Takes a dict with:
  - .serviceName: the name the process reports
  - .odg: the values below odg
*/}}
{{- define "ocm-k8s-toolkit.odg.telemetryEntry" -}}
{{- /* merge keeps what the first dict has: the type and the service name are set here. */}}
{{- toYaml (merge (dict "type" "telemetry.config.ocm.software/v1alpha1" "serviceName" .serviceName) (deepCopy .odg.telemetry)) }}
{{- end }}

{{/*
The OCM configuration of a process of the service, as YAML. Takes a dict with:
  - .roles: the roles the process runs
  - .serviceName: the name the process reports in its telemetry
  - .tls: true for the process that serves the certificate of odg.tlsSecretName
  - .context: the root context

The entries: odg.config with the roles, scan.config with a generated entry for every
scanner of this chart that odg.scan.scanners does not name, triage.config when a
policy is proposed, telemetry.config, and odg.extraConfigurations as they are.
*/}}
{{- define "ocm-k8s-toolkit.odg.config" -}}
{{- $odg := include "ocm-k8s-toolkit.odg.values" .context | fromYaml }}
{{- $config := deepCopy $odg.config }}
{{- $_ := set $config "type" "odg.config.ocm.software/v1alpha1" }}
{{- $_ := set $config "roles" .roles }}
{{- $server := deepCopy (get $config "server" | default dict) }}
{{- $_ := set $server "bindAddress" (get $server "bindAddress" | default ":8082") }}
{{- if and .tls $odg.tlsSecretName }}
{{- /* The key pair of the Secret, see the tls volume of the Deployment. */}}
{{- $_ := set $server "tls" (dict "certFile" "/etc/odg/tls/tls.crt" "keyFile" "/etc/odg/tls/tls.key") }}
{{- end }}
{{- $_ := set $config "server" $server }}
{{- $entries := list $config }}

{{- $scan := deepCopy $odg.scan }}
{{- $_ := set $scan "type" "scan.config.ocm.software/v1alpha1" }}
{{- $scanners := get $scan "scanners" | default list }}
{{- $names := list }}
{{- range $scanners }}
{{- $names = append $names .name }}
{{- end }}
{{- $generated := list }}
{{- range (include "ocm-k8s-toolkit.odg.scanners" .context | fromYaml).scanners }}
{{- if not (has .name $names) }}
{{- $generated = append $generated . }}
{{- $names = append $names .name }}
{{- $scanners = append $scanners .entry }}
{{- end }}
{{- end }}
{{- range $generated }}
{{- $from := get .entry "sbomFrom" | default "" }}
{{- if and $from (not (has $from $names)) }}
{{- fail (printf "odg.scanners: scanner %q is given the SBOMs of scanner %q (sbomFrom), which is neither enabled in odg.scanners nor configured in odg.scan.scanners" .name $from) }}
{{- end }}
{{- end }}
{{- if $scanners }}
{{- $_ := set $scan "scanners" $scanners }}
{{- end }}
{{- $entries = append $entries $scan }}

{{- if $odg.triage }}
{{- $entries = append $entries (merge (dict "type" "triage.config.ocm.software/v1alpha1") (deepCopy $odg.triage)) }}
{{- end }}
{{- $entries = append $entries (include "ocm-k8s-toolkit.odg.telemetryEntry" (dict "serviceName" .serviceName "odg" $odg) | fromYaml) }}
{{- range $odg.extraConfigurations }}
{{- $entries = append $entries . }}
{{- end }}
{{- toYaml (dict "type" "generic.config.ocm.software/v1" "configurations" $entries) }}
{{- end }}

{{/*
The two OCM configuration files of the service, as the data of a ConfigMap:
service.yaml for the processes that serve the API and schedule, dispatcher.yaml for
those that work off the scan queue. The migration hook carries a copy.
*/}}
{{- define "ocm-k8s-toolkit.odg.configData" -}}
service.yaml: |
    {{- include "ocm-k8s-toolkit.odg.config" (dict "roles" (list "api" "scheduler") "serviceName" "odg" "tls" true "context" .) | nindent 4 }}
dispatcher.yaml: |
    {{- include "ocm-k8s-toolkit.odg.config" (dict "roles" (list "dispatcher") "serviceName" "odg-dispatcher" "tls" false "context" .) | nindent 4 }}
{{- end }}

{{/*
Arguments, volume mounts and volumes of a container that runs the odg binary with
the configuration of the service: the ConfigMap with the given key and, when one is
named, a Secret with further OCM configuration (credentials). Each takes a dict with:
  - .command: the command of the binary (serve, migrate, ...) and its own flags
  - .key: the key of the ConfigMap (service.yaml or dispatcher.yaml)
  - .configMap: the name of the ConfigMap
  - .secretRef: {name, key} of the Secret, name may be empty
*/}}
{{- define "ocm-k8s-toolkit.odg.args" -}}
{{- range .command -}}
- {{ . }}
{{ end -}}
- --ocm-config=/etc/ocm/{{ .key }}
{{- if .secretRef.name }}
- --ocm-config=/etc/ocm-secret/{{ .secretRef.key | default ".ocmconfig" }}
{{- end }}
{{- end }}

{{- define "ocm-k8s-toolkit.odg.configVolumeMounts" -}}
- mountPath: /etc/ocm
  name: ocm-config
  readOnly: true
{{- if .secretRef.name }}
- mountPath: /etc/ocm-secret
  name: ocm-secret
  readOnly: true
{{- end }}
{{- end }}

{{- define "ocm-k8s-toolkit.odg.configVolumes" -}}
- configMap:
    name: {{ .configMap }}
  name: ocm-config
{{- if .secretRef.name }}
- name: ocm-secret
  secret:
    secretName: {{ .secretRef.name }}
{{- end }}
{{- end }}
