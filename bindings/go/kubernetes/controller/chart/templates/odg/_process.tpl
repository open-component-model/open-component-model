{{/*
A Deployment of the odg binary running "serve": the service (roles api and
scheduler) and the dispatcher differ in what is passed here. Takes a dict with:
  - .component: odg or odg-dispatcher, also the suffix of the name
  - .replicas: number of pods
  - .key: the key of the ConfigMap of the service the process reads
  - .resources: resources of the container
  - .tmpSizeLimit: size limit of the volume at /tmp; empty: none
  - .tls: true for the process that serves the certificate of odg.tlsSecretName
  - .context: the root context

Every process serves /healthz, /ready and /metrics on the port of
odg.config.server.bindAddress, whatever its roles.
*/}}
{{- define "ocm-k8s-toolkit.odg.process" -}}
{{- $root := .context }}
{{- $odg := include "ocm-k8s-toolkit.odg.values" $root | fromYaml }}
{{- $labels := dict "component" .component "context" $root }}
{{- $name := include "ocm-k8s-toolkit.resourceName" (dict "suffix" .component "context" $root) }}
{{- $tls := and .tls (ne (toString $odg.tlsSecretName) "") }}
{{- $files := dict "command" (list "serve") "key" .key "configMap" (include "ocm-k8s-toolkit.resourceName" (dict "suffix" "odg" "context" $root)) "secretRef" $odg.ocmConfigSecretRef -}}
apiVersion: apps/v1
kind: Deployment
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.labels" $labels | nindent 8 }}
    name: {{ $name }}
    namespace: {{ $root.Release.Namespace }}
spec:
    replicas: {{ .replicas }}
    selector:
        matchLabels:
            {{- include "ocm-k8s-toolkit.odg.selectorLabels" $labels | nindent 12 }}
    template:
        metadata:
            annotations:
                kubectl.kubernetes.io/default-container: odg
                {{- /* The process reads its OCM configuration only at startup, so a change must restart the pods. */}}
                checksum/ocm-config: {{ include "ocm-k8s-toolkit.odg.configData" $root | sha256sum }}
            labels:
                {{- include "ocm-k8s-toolkit.odg.selectorLabels" $labels | nindent 16 }}
        spec:
            {{- /* The service asks nothing of the cluster it runs in: no token, no role, no service account of its own. */}}
            automountServiceAccountToken: false
            containers:
                - args:
                    {{- include "ocm-k8s-toolkit.odg.args" $files | nindent 20 }}
                  command:
                    - /odg
                  env:
                    {{- include "ocm-k8s-toolkit.odg.podEnv" . | nindent 20 }}
                  image: {{ include "ocm-k8s-toolkit.odg.image" $odg.image | quote }}
                  imagePullPolicy: {{ $odg.image.pullPolicy }}
                  livenessProbe:
                    httpGet:
                        path: /healthz
                        port: http
                        {{- if $tls }}
                        scheme: HTTPS
                        {{- end }}
                    initialDelaySeconds: 15
                    periodSeconds: 20
                  name: odg
                  ports:
                    - containerPort: {{ include "ocm-k8s-toolkit.odg.port" $root }}
                      name: http
                      protocol: TCP
                  {{- /* Ready is "the database answers and every role of the process runs". */}}
                  readinessProbe:
                    httpGet:
                        path: /ready
                        port: http
                        {{- if $tls }}
                        scheme: HTTPS
                        {{- end }}
                    initialDelaySeconds: 5
                    periodSeconds: 10
                  resources:
                    {{- with .resources }}
                    {{- toYaml . | nindent 20 }}
                    {{- else }}
                    {}
                    {{- end }}
                  securityContext:
                    {{- include "ocm-k8s-toolkit.odg.containerSecurityContext" . | nindent 20 }}
                  volumeMounts:
                    - mountPath: /tmp
                      name: tmp
                    {{- include "ocm-k8s-toolkit.odg.configVolumeMounts" $files | nindent 20 }}
                    {{- if $tls }}
                    - mountPath: /etc/odg/tls
                      name: tls
                      readOnly: true
                    {{- end }}
            securityContext:
                {{- include "ocm-k8s-toolkit.odg.podSecurityContext" . | nindent 16 }}
            {{- /* Above the 25s a process gives its requests and scans to end (server.shutdownGrace). */}}
            terminationGracePeriodSeconds: 30
            volumes:
                - emptyDir:
                    {{- with .tmpSizeLimit }}
                    sizeLimit: {{ . }}
                    {{- else }}
                    {}
                    {{- end }}
                  name: tmp
                {{- include "ocm-k8s-toolkit.odg.configVolumes" $files | nindent 16 }}
                {{- if $tls }}
                - name: tls
                  secret:
                    defaultMode: 420
                    secretName: {{ $odg.tlsSecretName }}
                {{- end }}
{{- end }}
