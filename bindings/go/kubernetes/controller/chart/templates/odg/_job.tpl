{{/*
The pod template of a Job that runs one command of the odg binary with the
configuration of the service. Takes a dict with:
  - .component: value of the label app.kubernetes.io/component
  - .command: the command of the binary and its own flags
  - .configMap: the ConfigMap with the key service.yaml
  - .secretRef: {name, key} of the Secret with the credentials of the service
  - .extraSecretRef: optional {name, key} of a Secret with credentials only this Job needs
  - .restartPolicy: Never or OnFailure
  - .context: the root context
*/}}
{{- define "ocm-k8s-toolkit.odg.jobPod" -}}
{{- $root := .context }}
{{- $odg := include "ocm-k8s-toolkit.odg.values" $root | fromYaml }}
{{- $extra := .extraSecretRef | default (dict "name" "") }}
{{- $files := dict "command" .command "key" "service.yaml" "configMap" .configMap "secretRef" .secretRef -}}
metadata:
    labels:
        {{- include "ocm-k8s-toolkit.odg.selectorLabels" (dict "component" .component "context" $root) | nindent 8 }}
spec:
    automountServiceAccountToken: false
    containers:
        - args:
            {{- include "ocm-k8s-toolkit.odg.args" $files | nindent 12 }}
            {{- if $extra.name }}
            - --ocm-config=/etc/ocm-job-secret/{{ $extra.key | default ".ocmconfig" }}
            {{- end }}
          command:
            - /odg
          env:
            {{- include "ocm-k8s-toolkit.odg.podEnv" . | nindent 12 }}
          image: {{ include "ocm-k8s-toolkit.odg.image" $odg.image | quote }}
          imagePullPolicy: {{ $odg.image.pullPolicy }}
          name: odg
          resources:
            {{- with $odg.resources }}
            {{- toYaml . | nindent 12 }}
            {{- else }}
            {}
            {{- end }}
          securityContext:
            {{- include "ocm-k8s-toolkit.odg.containerSecurityContext" . | nindent 12 }}
          volumeMounts:
            - mountPath: /tmp
              name: tmp
            {{- include "ocm-k8s-toolkit.odg.configVolumeMounts" $files | nindent 12 }}
            {{- if $extra.name }}
            - mountPath: /etc/ocm-job-secret
              name: ocm-job-secret
              readOnly: true
            {{- end }}
    restartPolicy: {{ .restartPolicy }}
    securityContext:
        {{- include "ocm-k8s-toolkit.odg.podSecurityContext" . | nindent 8 }}
    volumes:
        - emptyDir: {}
          name: tmp
        {{- include "ocm-k8s-toolkit.odg.configVolumes" $files | nindent 8 }}
        {{- if $extra.name }}
        - name: ocm-job-secret
          secret:
            secretName: {{ $extra.name }}
        {{- end }}
{{- end }}
