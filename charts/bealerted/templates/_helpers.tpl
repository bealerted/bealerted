{{/* What the programs need. The grace is the one of their systemd services. */}}
{{- define "bealerted.programs" -}}
bealerted: {port: 8880, state: true, grace: 60}
ba-dashboard: {port: 8881, state: true, grace: 30}
ba-display: {port: 8882, state: false, grace: 30}
ba-incident: {port: 8883, state: true, grace: 60}
ba-status: {port: 8884, state: true, grace: 45}
ba-inventory: {port: 8885, state: false, grace: 30}
ba-action: {port: 8886, state: true, grace: 300}
{{- end }}

{{/*
As most charts do: the release, with the name of the chart unless it has it already. A StatefulSet has a name
of 52 characters at most, and "-ba-inventory" is the longest end.
*/}}
{{- define "bealerted.base" -}}
{{- $name := ternary .Release.Name (printf "%s-bealerted" .Release.Name) (contains "bealerted" .Release.Name) }}
{{- .Values.fullnameOverride | default $name | trunc 39 | trimSuffix "-" }}
{{- end }}

{{/* The name of the objects of a program: for bealerted, without anything more. */}}
{{- define "bealerted.name" -}}
{{- include "bealerted.base" .root }}{{ if ne .program "bealerted" }}-{{ .program }}{{ end }}
{{- end }}

{{- define "bealerted.selector" -}}
app.kubernetes.io/name: {{ .program }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end }}

{{- define "bealerted.labels" -}}
{{ include "bealerted.selector" . }}
app.kubernetes.io/part-of: bealerted
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" }}
{{- end }}

{{/*
The settings of a program: its own ones, then the defaults. An empty value of the program counts, such as
false, so this is not mergeOverwrite.
*/}}
{{- define "bealerted.settings" -}}
{{- $all := deepCopy .root.Values.defaults }}
{{- range $name, $value := index .root.Values .program }}
{{- if and (kindIs "map" $value) (kindIs "map" (index $all $name)) (has $name (list "configFrom" "persistence" "service" "ingress")) }}
{{- $section := index $all $name }}
{{- range $key, $one := $value }}{{ $_ := set $section $key $one }}{{ end }}
{{- else }}
{{- $_ := set $all $name $value }}
{{- end }}
{{- end }}
{{- toYaml $all }}
{{- end }}

{{/* The key of a file in the ConfigMap, which has no directory. */}}
{{- define "bealerted.key" -}}
{{- . | replace "/" "__" }}
{{- end }}

{{/* The files of a program, for its ConfigMap. */}}
{{- define "bealerted.files" -}}
{{ .program }}.yml: {{ required (printf "%s.config is required, or %s.configFrom: it is the configuration of the program" .program .program) .settings.config | toJson }}
{{- range $name, $content := .settings.files }}
{{ include "bealerted.key" $name }}: {{ $content | toJson }}
{{- end }}
{{- end }}

{{- define "bealerted.pod" -}}
{{- $s := .settings }}
{{- $name := include "bealerted.name" . }}
{{- $several := gt (int ($s.replicas | default 1)) 1 }}
{{- $from := $s.configFrom }}
{{- $reads := and (eq .program "bealerted") (or $s.kubernetes.rules $s.kubernetes.discovery) }}
metadata:
  labels:
    {{- include "bealerted.labels" . | nindent 4 }}
    {{- with $s.podLabels }}{{ toYaml . | nindent 4 }}{{ end }}
  annotations:
    {{- if not (or $from.configMap $from.secret) }}
    # A change of the configuration replaces the pod.
    checksum/config: {{ include "bealerted.files" . | sha256sum }}
    {{- end }}
    {{- with $s.podAnnotations }}{{ toYaml . | nindent 4 }}{{ end }}
spec:
  {{- with .root.Values.imagePullSecrets }}
  imagePullSecrets:
    {{- range . }}
    - name: {{ . }}
    {{- end }}
  {{- end }}
  {{- if $s.serviceAccountName }}
  serviceAccountName: {{ $s.serviceAccountName }}
  automountServiceAccountToken: true
  {{- else if $reads }}
  serviceAccountName: {{ $name }}
  automountServiceAccountToken: true
  {{- else }}
  automountServiceAccountToken: false
  {{- end }}
  # The variables that Kubernetes adds for each service are not for these programs.
  enableServiceLinks: false
  terminationGracePeriodSeconds: {{ .about.grace }}
  {{- if eq .program "ba-action" }}
  # Something must clean up what the commands leave behind.
  shareProcessNamespace: true
  {{- end }}
  securityContext:
    {{- toYaml .root.Values.podSecurityContext | nindent 4 }}
  {{- with $s.priorityClassName }}
  priorityClassName: {{ . }}
  {{- end }}
  {{- with $s.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $s.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- if $s.affinity }}
  affinity:
    {{- toYaml $s.affinity | nindent 4 }}
  {{- else if $several }}
  affinity:
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
        - weight: 100
          podAffinityTerm:
            topologyKey: kubernetes.io/hostname
            labelSelector:
              matchLabels:
                {{- include "bealerted.selector" . | nindent 16 }}
  {{- end }}
  containers:
    - name: {{ .program }}
      image: {{ $s.image | default (printf "%s/%s:%s" .root.Values.image.registry .program (.root.Values.image.tag | default .root.Chart.AppVersion)) }}
      imagePullPolicy: {{ .root.Values.image.pullPolicy }}
      args:
        - run
        - --config=/etc/{{ .program }}/{{ .program }}.yml
        - --listen=:{{ .about.port }}
        {{- if eq .program "bealerted" }}
        - --storage-path=/var/lib/bealerted
        {{- if $several }}
        {{- $scheme := ternary "https" "http" $s.https }}
        {{- range $i := until (int $s.replicas) }}
        - --cluster-peer={{ $scheme }}://{{ $name }}-{{ $i }}.{{ $name }}-pods.{{ $.root.Release.Namespace }}.svc:{{ $.about.port }}
        {{- end }}
        - --cluster-token-file=/cluster/token
        {{- end }}
        {{- end }}
      {{- with $s.env }}
      env:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with $s.envFrom }}
      envFrom:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      ports:
        - name: http
          containerPort: {{ .about.port }}
      # A start may wait for the other instances, for Kubernetes or for a database.
      startupProbe:
        {{- include "bealerted.probe" (dict "path" "/-/healthy" "https" $s.https) | nindent 8 }}
        periodSeconds: 2
        failureThreshold: 150
      readinessProbe:
        {{- include "bealerted.probe" (dict "path" "/-/ready" "https" $s.https) | nindent 8 }}
        periodSeconds: 10
      livenessProbe:
        {{- include "bealerted.probe" (dict "path" "/-/healthy" "https" $s.https) | nindent 8 }}
        periodSeconds: 30
        timeoutSeconds: 5
      securityContext:
        {{- toYaml .root.Values.securityContext | nindent 8 }}
      {{- with $s.resources }}
      resources:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      volumeMounts:
        - name: config
          mountPath: /etc/{{ .program }}
          readOnly: true
        {{- if .about.state }}
        - name: state
          mountPath: /var/lib/{{ .program }}
        {{- end }}
        {{- range $i, $secret := $s.secrets }}
        - name: secret-{{ $i }}
          mountPath: /secrets/{{ $secret }}
          readOnly: true
        {{- end }}
        {{- if and $several (eq .program "bealerted") }}
        - name: cluster
          mountPath: /cluster
          readOnly: true
        {{- end }}
        {{- with $s.extraVolumeMounts }}{{ toYaml . | nindent 8 }}{{ end }}
  volumes:
    - name: config
      {{- if $from.secret }}
      secret:
        secretName: {{ $from.secret }}
      {{- else if $from.configMap }}
      configMap:
        name: {{ $from.configMap }}
      {{- else }}
      configMap:
        name: {{ $name }}
        items:
          - {key: {{ .program }}.yml, path: {{ .program }}.yml}
          {{- range $file, $_ := $s.files }}
          - {key: {{ include "bealerted.key" $file | quote }}, path: {{ $file | quote }}}
          {{- end }}
      {{- end }}
    {{- if and .about.state (not $s.persistence.enabled) }}
    - name: state
      emptyDir: {}
    {{- end }}
    {{- range $i, $secret := $s.secrets }}
    - name: secret-{{ $i }}
      secret:
        secretName: {{ $secret }}
    {{- end }}
    {{- if and $several (eq .program "bealerted") }}
    - name: cluster
      secret:
        secretName: {{ required "bealerted.clusterToken.secret is required with several replicas: a secret with the token that they share" $s.clusterToken.secret }}
        items:
          - {key: {{ $s.clusterToken.key | default "token" }}, path: token}
    {{- end }}
    {{- with $s.extraVolumes }}{{ toYaml . | nindent 4 }}{{ end }}
{{- end }}

{{- define "bealerted.probe" -}}
httpGet:
  path: {{ .path }}
  port: http
  {{- if .https }}
  scheme: HTTPS
  {{- end }}
{{- end }}
