{{/*
The scanner services of Open Delivery Gear. Every scanner is rendered by the one
template "ocm-k8s-toolkit.odg.scanner" from a description that
"ocm-k8s-toolkit.odg.scanners" makes of the values: the scanners this chart knows
(Trivy, Grype, the licence scanner, Black Duck, BDBA, ClamAV) and those of odg.scanners.extra.
Adding a scanner touches nothing else: the service is told about it by an entry in
its scan.config, which is generated from the same description.
*/}}

{{/*
The scanners that are enabled, as YAML: {scanners: [...]}. Each has:

  name           name of the scanner, the datasource of its findings
  builtin        true for a scanner this chart knows
  component      value of the label app.kubernetes.io/component
  fullname       name of its objects
  image          image reference
  pullPolicy     image pull policy
  command        command of the container; absent: the entrypoint of the image
  replicas       number of pods
  port           port the scanner listens on
  configEntries  OCM configuration entries of the process; empty: no ConfigMap
  secretRef      {name, key} of a Secret with further OCM configuration; name may be empty
  cache          absent, or {path, persistent, size} of the directory of its databases
  egress         absent, or {rules} for a scanner that fetches content itself and gets a
                 NetworkPolicy for the way out to the registries; rules may be empty
  resources      resources of the container
  entry          the entry of the scanner in the scan.config of the service

The concurrency of a generated entry is what the scanner admits, shared among the
dispatchers: replicas x maxConcurrentScans / dispatcher replicas, at least 1. More
would be answered 429 and go back to the queue for half a minute each time.
*/}}
{{- define "ocm-k8s-toolkit.odg.scanners" -}}
{{- $root := . }}
{{- $odg := include "ocm-k8s-toolkit.odg.values" . | fromYaml }}
{{- $dispatchers := max 1 (int $odg.dispatcher.replicas) }}
{{- /*
What the chart knows about its scanners beyond their values. A request to Grype
covers two runs per platform, so its timeout is that of two full runs (scanTimeout,
10m each) plus the transfer; Black Duck bounds a request itself after 25m
(scanTimeout), and its remediation states only arrive with a resync. The same holds
for BDBA: its timeout stays above the 25m of its scanTimeout, and what people decide
in BDBA arrives with a resync. maxConcurrentScans is what the scanner admits when its
config does not say: the default of the binary, for a scanner whose values set none.
A request to ClamAV is one run of clamscan over every platform of the artifact, which
the scanner bounds itself after 30m (scanTimeout): its timeout leaves room for the
transfer and for unpacking the layers. Newer signatures start no scans (the content
would have to be downloaded again each time): every artifact is scanned again at the
resync interval, a week.
*/}}
{{- $known := dict
    "trivy" (dict "cacheDir" "/var/cache/trivy" "timeout" "15m" "fetches" true)
    "grype" (dict "cacheDir" "/var/cache/grype" "timeout" "30m" "fetches" true)
    "license" (dict "timeout" "15m")
    "blackduck" (dict "timeout" "30m" "resyncInterval" "24h")
    "bdba" (dict "timeout" "30m" "resyncInterval" "24h" "maxConcurrentScans" 2)
    "clamav" (dict "cacheDir" "/var/cache/clamav" "timeout" "45m" "resyncInterval" "168h" "maxConcurrentScans" 2) }}
{{- $scanners := list }}
{{- $names := list }}
{{- range $name := list "trivy" "grype" "license" "blackduck" "bdba" "clamav" }}
{{- $values := get $odg.scanners $name }}
{{- if $values.enabled }}
{{- $about := get $known $name }}
{{- $fullname := include "ocm-k8s-toolkit.resourceName" (dict "suffix" (printf "odg-%s-scanner" $name) "context" $root) }}
{{- $replicas := int $values.replicas }}
{{- $secretRef := get $values "ocmConfigSecretRef" | default (dict "name" "" "key" ".ocmconfig") }}

{{- $config := deepCopy ($values.config | default dict) }}
{{- $_ := set $config "type" (printf "%s.scanner.config.ocm.software/v1alpha1" $name) }}
{{- $server := deepCopy (get $config "server" | default dict) }}
{{- $_ := set $server "bindAddress" (get $server "bindAddress" | default ":8080") }}
{{- $_ := set $config "server" $server }}
{{- $port := regexFind "[0-9]+$" (toString $server.bindAddress) | int }}

{{- $scanner := dict "name" $name "builtin" true "component" (printf "odg-%s-scanner" $name) "fullname" $fullname
    "image" (include "ocm-k8s-toolkit.odg.image" $values.image) "pullPolicy" $values.image.pullPolicy
    "command" (list (printf "/%s-scanner" $name)) "replicas" $replicas "port" $port
    "secretRef" $secretRef "resources" ($values.resources | default dict) }}

{{- if hasKey $about "cacheDir" }}
{{- $persistence := $values.cache.persistence }}
{{- if and $persistence.enabled (gt $replicas 1) }}
{{- fail (printf "odg.scanners.%s.cache.persistence.enabled=true requires odg.scanners.%s.replicas=1: the cache directory belongs to one scanner process, and the replicas would share the one volume" $name $name) }}
{{- end }}
{{- /* The directory is the one the cache volume is mounted at. */}}
{{- $_ := set $config "cacheDir" $about.cacheDir }}
{{- $_ := set $scanner "cache" (dict "path" $about.cacheDir "persistent" $persistence.enabled "size" $persistence.size) }}
{{- end }}

{{- /*
A scanner that can fetch content itself (pull an image from its registry instead of
being sent it) is told to by its own configuration: it then declares the target kind
"reference". That is one of two switches. The other is the service's: the entry of the
scanner in its scan.config says fetch: reference, which the chart never generates.
*/}}
{{- if get $about "fetches" }}
{{- $fetch := get $values "fetch" | default dict }}
{{- $policy := get $fetch "networkPolicy" | default dict }}
{{- if get $fetch "enabled" }}
{{- $_ := set $config "fetch" (merge (dict "enabled" true) (deepCopy (get $config "fetch" | default dict))) }}
{{- if get $policy "enabled" }}
{{- $_ := set $scanner "egress" (dict "rules" (get $policy "egress" | default list)) }}
{{- end }}
{{- else if get $policy "enabled" }}
{{- fail (printf "odg.scanners.%s.fetch.networkPolicy.enabled=true requires odg.scanners.%s.fetch.enabled=true: the policy opens the way to registries for a scanner that fetches content itself" $name $name) }}
{{- end }}
{{- end }}

{{- if eq $name "blackduck" }}
{{- if not (get $config "url") }}
{{- fail "odg.scanners.blackduck.config.url is required when odg.scanners.blackduck.enabled=true: the base URL of the Black Duck server" }}
{{- end }}
{{- if not $secretRef.name }}
{{- fail "odg.scanners.blackduck.ocmConfigSecretRef.name is required when odg.scanners.blackduck.enabled=true: the Secret with the credentials.config entry that holds the apiToken for the consumer identity BlackDuck/v1 of the server" }}
{{- end }}
{{- end }}
{{- if eq $name "bdba" }}
{{- if not (get $config "url") }}
{{- fail "odg.scanners.bdba.config.url is required when odg.scanners.bdba.enabled=true: the base URL of the BDBA server" }}
{{- end }}
{{- if not (get $config "group") }}
{{- fail "odg.scanners.bdba.config.group is required when odg.scanners.bdba.enabled=true: the id of the BDBA group the scans are uploaded to, an integer of at least 1" }}
{{- end }}
{{- if not $secretRef.name }}
{{- fail "odg.scanners.bdba.ocmConfigSecretRef.name is required when odg.scanners.bdba.enabled=true: the Secret with the credentials.config entry that holds the apiToken for the consumer identity BDBA/v1 of the server" }}
{{- end }}
{{- end }}

{{- $_ := set $scanner "configEntries" (list $config (include "ocm-k8s-toolkit.odg.telemetryEntry" (dict "serviceName" (printf "odg-%s-scanner" $name) "odg" $odg) | fromYaml)) }}

{{- $entry := dict "name" $name "endpoint" (printf "http://%s:%d" $fullname $port)
    "concurrency" (max 1 (div (mul $replicas (int (get $config "maxConcurrentScans" | default (get $about "maxConcurrentScans")))) $dispatchers))
    "timeout" $about.timeout }}
{{- with get $values "sbomFrom" }}
{{- $_ := set $entry "sbomFrom" . }}
{{- end }}
{{- with get $about "resyncInterval" }}
{{- $_ := set $entry "resyncInterval" . }}
{{- end }}
{{- $_ := set $scanner "entry" $entry }}

{{- $scanners = append $scanners $scanner }}
{{- $names = append $names $name }}
{{- end }}
{{- end }}

{{- range $index, $values := $odg.scanners.extra }}
{{- $name := get $values "name" | default "" | toString }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" $name) }}
{{- fail (printf "odg.scanners.extra[%d]: invalid scanner name %q: must be a DNS-1123 label (lower case letters, digits and '-', at most 63 characters)" $index $name) }}
{{- end }}
{{- if or (has $name $names) (has $name (list "trivy" "grype" "license" "blackduck" "bdba" "clamav")) }}
{{- fail (printf "odg.scanners.extra[%d]: the name %q is taken: by another entry or by a scanner of this chart (odg.scanners.%s)" $index $name $name) }}
{{- end }}
{{- $image := get $values "image" | default dict }}
{{- if not (and (get $image "repository") (get $image "tag")) }}
{{- fail (printf "odg.scanners.extra[%d]: image.repository and image.tag are required for scanner %q" $index $name) }}
{{- end }}
{{- $fullname := include "ocm-k8s-toolkit.resourceName" (dict "suffix" (printf "odg-%s-scanner" $name) "context" $root) }}
{{- $port := get $values "port" | default 8080 | int }}
{{- /* What the service is told about the scanner: the fields of a scanner entry, name and endpoint set here. */}}
{{- $entry := merge (dict "name" $name "endpoint" (printf "http://%s:%d" $fullname $port)) (deepCopy (get $values "scan" | default dict)) }}
{{- $scanners = append $scanners (dict "name" $name "builtin" false "component" (printf "odg-%s-scanner" $name) "fullname" $fullname
    "image" (include "ocm-k8s-toolkit.odg.image" $image) "pullPolicy" (get $image "pullPolicy" | default "IfNotPresent")
    "replicas" (get $values "replicas" | default 1 | int) "port" $port
    "configEntries" (get $values "config" | default list) "secretRef" (dict "name" "" "key" ".ocmconfig")
    "resources" (get $values "resources" | default dict) "entry" $entry) }}
{{- $names = append $names $name }}
{{- end }}
{{- toYaml (dict "scanners" $scanners) }}
{{- end }}

{{/*
The objects of the scanner of this chart with the given name, when it is enabled.
Takes a dict with:
  - .name: trivy, grype, license, blackduck, bdba or clamav
  - .context: the root context
*/}}
{{- define "ocm-k8s-toolkit.odg.builtinScanner" -}}
{{- $root := .context }}
{{- $name := .name }}
{{- if (include "ocm-k8s-toolkit.odg.values" $root | fromYaml).enabled }}
{{- range (include "ocm-k8s-toolkit.odg.scanners" $root | fromYaml).scanners }}
{{- if and .builtin (eq .name $name) }}
{{- include "ocm-k8s-toolkit.odg.scanner" (dict "scanner" . "context" $root) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{/*
ConfigMap, Deployment and Service of one scanner (and the claim of its cache volume
when that is to outlive the pod). Takes a dict with:
  - .scanner: a description of "ocm-k8s-toolkit.odg.scanners"
  - .context: the root context

A scanner of this chart is asked /healthz and /readyz, which every scanner binary of
Open Delivery Gear serves. Any other scanner is only known to implement the scanner
contract: it is ready when it answers GET /v1/capabilities, and alive while it
accepts connections.
*/}}
{{- define "ocm-k8s-toolkit.odg.scanner" -}}
{{- $scanner := .scanner }}
{{- $root := .context }}
{{- $labels := dict "component" $scanner.component "context" $root }}
{{- $configured := not (empty $scanner.configEntries) }}
{{- /* Whether the databases of the scanner are kept in a volume claim. */}}
{{- $persistent := get (get $scanner "cache" | default dict) "persistent" | default false }}
{{- $config := "" }}
{{- if $configured }}
{{- $config = toYaml (dict "type" "generic.config.ocm.software/v1" "configurations" $scanner.configEntries) }}
---
apiVersion: v1
kind: ConfigMap
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.labels" $labels | nindent 8 }}
    name: {{ $scanner.fullname }}
    namespace: {{ $root.Release.Namespace }}
data:
    config.yaml: |
        {{- $config | nindent 8 }}
{{- end }}
{{- if $persistent }}
---
{{- /* The databases of the scanner survive its pod: a new pod is ready without downloading them again. */}}
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.labels" $labels | nindent 8 }}
    name: {{ $scanner.fullname }}-cache
    namespace: {{ $root.Release.Namespace }}
spec:
    accessModes:
        - ReadWriteOnce
    resources:
        requests:
            storage: {{ $scanner.cache.size }}
{{- end }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.labels" $labels | nindent 8 }}
    name: {{ $scanner.fullname }}
    namespace: {{ $root.Release.Namespace }}
spec:
    replicas: {{ $scanner.replicas }}
    selector:
        matchLabels:
            {{- include "ocm-k8s-toolkit.odg.selectorLabels" $labels | nindent 12 }}
    {{- if $persistent }}
    {{- /* The volume can be attached to one pod: the old pod goes before the new one comes. */}}
    strategy:
        type: Recreate
    {{- end }}
    template:
        metadata:
            annotations:
                kubectl.kubernetes.io/default-container: scanner
                {{- if $configured }}
                {{- /* A scanner reads its OCM configuration only at startup, so a change must restart the pods. */}}
                checksum/ocm-config: {{ $config | sha256sum }}
                {{- end }}
            labels:
                {{- include "ocm-k8s-toolkit.odg.selectorLabels" $labels | nindent 16 }}
        spec:
            {{- /* A scanner is sent what it scans and asks nobody: it has no use for a token of the cluster. */}}
            automountServiceAccountToken: false
            containers:
                - name: scanner
                  {{- with $scanner.command }}
                  command:
                    {{- toYaml . | nindent 20 }}
                  {{- end }}
                  {{- if $configured }}
                  args:
                    - --ocm-config=/etc/ocm/config.yaml
                    {{- if $scanner.secretRef.name }}
                    - --ocm-config=/etc/ocm-secret/{{ $scanner.secretRef.key | default ".ocmconfig" }}
                    {{- end }}
                  {{- end }}
                  env:
                    {{- include "ocm-k8s-toolkit.odg.podEnv" . | nindent 20 }}
                  image: {{ $scanner.image | quote }}
                  imagePullPolicy: {{ $scanner.pullPolicy }}
                  livenessProbe:
                    {{- if $scanner.builtin }}
                    httpGet:
                        path: /healthz
                        port: http
                    {{- else }}
                    tcpSocket:
                        port: http
                    {{- end }}
                    initialDelaySeconds: 15
                    periodSeconds: 20
                  ports:
                    - containerPort: {{ $scanner.port }}
                      name: http
                      protocol: TCP
                  {{- /*
                  Ready is "can scan": a scanner with a vulnerability database is not ready
                  before it has one, which takes minutes on a first start without a cache.
                  */}}
                  readinessProbe:
                    httpGet:
                        path: {{ ternary "/readyz" "/v1/capabilities" $scanner.builtin }}
                        port: http
                    initialDelaySeconds: 5
                    periodSeconds: 10
                  resources:
                    {{- with $scanner.resources }}
                    {{- toYaml . | nindent 20 }}
                    {{- else }}
                    {}
                    {{- end }}
                  securityContext:
                    {{- include "ocm-k8s-toolkit.odg.containerSecurityContext" . | nindent 20 }}
                  volumeMounts:
                    {{- /* What a scan is sent, and what a tool unpacks of it. */}}
                    - mountPath: /tmp
                      name: tmp
                    {{- with $scanner.cache }}
                    - mountPath: {{ .path }}
                      name: cache
                    {{- end }}
                    {{- if $configured }}
                    - mountPath: /etc/ocm
                      name: ocm-config
                      readOnly: true
                    {{- if $scanner.secretRef.name }}
                    - mountPath: /etc/ocm-secret
                      name: ocm-secret
                      readOnly: true
                    {{- end }}
                    {{- end }}
            securityContext:
                {{- include "ocm-k8s-toolkit.odg.podSecurityContext" . | nindent 16 }}
                {{- if $persistent }}
                {{- /* A claimed volume comes owned by root: this makes the kubelet hand it to the group the scanner runs as. An emptyDir is writable by everyone. */}}
                fsGroup: 65532
                {{- end }}
            terminationGracePeriodSeconds: 30
            volumes:
                - emptyDir: {}
                  name: tmp
                {{- with $scanner.cache }}
                {{- if .persistent }}
                - name: cache
                  persistentVolumeClaim:
                    claimName: {{ $scanner.fullname }}-cache
                {{- else }}
                {{- /* Gone with the pod: a new pod downloads the databases before it is ready. */}}
                - emptyDir:
                    sizeLimit: {{ .size }}
                  name: cache
                {{- end }}
                {{- end }}
                {{- if $configured }}
                - configMap:
                    name: {{ $scanner.fullname }}
                  name: ocm-config
                {{- if $scanner.secretRef.name }}
                - name: ocm-secret
                  secret:
                    secretName: {{ $scanner.secretRef.name }}
                {{- end }}
                {{- end }}
---
apiVersion: v1
kind: Service
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.labels" $labels | nindent 8 }}
    name: {{ $scanner.fullname }}
    namespace: {{ $root.Release.Namespace }}
spec:
    ports:
        - name: http
          port: {{ $scanner.port }}
          protocol: TCP
          targetPort: http
    selector:
        {{- include "ocm-k8s-toolkit.odg.selectorLabels" $labels | nindent 8 }}
{{- with $scanner.egress }}
---
{{- /*
A scanner that fetches content itself reaches registries, which a scanner that is sent
content never does. The policy is about the way out only: who may call the scanner is
left as it is. Its rules replace nothing but themselves: once a policy selects the
pods for egress, everything it does not name is closed where policies are enforced.
*/}}
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.labels" $labels | nindent 8 }}
    name: {{ $scanner.fullname }}-fetch
    namespace: {{ $root.Release.Namespace }}
spec:
    podSelector:
        matchLabels:
            {{- include "ocm-k8s-toolkit.odg.selectorLabels" $labels | nindent 12 }}
    policyTypes:
        - Egress
    egress:
        {{- with .rules }}
        {{- toYaml . | nindent 8 }}
        {{- else }}
        - ports:
            - port: 53
              protocol: UDP
            - port: 53
              protocol: TCP
        - ports:
            - port: 443
              protocol: TCP
        {{- end }}
{{- end }}
{{- end }}
