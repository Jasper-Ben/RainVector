{{/*
SPDX-License-Identifier: MIT

Names and labels, in the form every other chart uses so that a dashboard or
a NetworkPolicy can point at a cache without knowing how it was named.
*/}}
{{- define "rainvector.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "rainvector.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "rainvector.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "rainvector.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: rainvector
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/*
Which half of the cache a manifest describes: the half that answers
strangers, or the half that holds the key. They are separate Deployments
precisely because they are separate authorities (ADR 0003).
*/}}
{{- define "rainvector.selectorLabels" -}}
app.kubernetes.io/name: {{ include "rainvector.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "rainvector.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "rainvector.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
The port a cache answers on, out of the address it was told to listen on.
*/}}
{{- define "rainvector.containerPort" -}}
{{- .Values.cache.listen | splitList ":" | last | int -}}
{{- end -}}

{{- define "rainvector.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
{{- end -}}

{{/*
The store, spelled as arguments: the same fragment for both halves, because
the one thing a split deployment may not have is two opinions about where
the forecasts are. --root and --s3-bucket are alternatives, so this emits
exactly one of them; --s3-path-style and --s3-allow-insecure-http are flags
whose absence is the answer, which is why they are not passed as `false`.
*/}}
{{- define "rainvector.storeArgs" -}}
{{- if not (has .Values.storage.backend (list "filesystem" "s3")) -}}
{{- fail (printf "storage.backend is %p, and this chart knows only filesystem and s3" .Values.storage.backend) -}}
{{- else if eq .Values.storage.backend "filesystem" -}}
- --root
- {{ .Values.storage.filesystem.mountPath | quote }}
{{- else -}}
- --s3-bucket
- {{ required "storage.s3.bucket names the bucket a bucket-backed cache writes to; nothing else in this chart decides where the forecasts are" .Values.storage.s3.bucket | quote }}
{{- with .Values.storage.s3.endpoint }}
- --s3-endpoint
- {{ . | quote }}
{{- end }}
{{- with .Values.storage.s3.region }}
- --s3-region
- {{ . | quote }}
{{- end }}
{{- with .Values.storage.s3.prefix }}
- --s3-prefix
- {{ . | quote }}
{{- end }}
{{- if .Values.storage.s3.pathStyle }}
- --s3-path-style
{{- end }}
{{- if .Values.storage.s3.allowInsecureHTTP }}
- --s3-allow-insecure-http
{{- end }}
{{- end -}}
{{- end -}}

{{/*
The environment of a container that touches the store. Static storage
credentials, when a Secret supplies them, arrive in the names the SDK looks
in; region arrives whether or not a Secret does, because a bucket in a region
is addressed by both. No value is ever written here: names only, and the
Secret is the operator's to create.

It is called with (dict "root" . "serving" BOOL) because the two halves may be
given different Secrets: DESIGN.md 8.1 keeps the write credential with the
publisher and asks that what answers strangers can only read, and the only way
a chart can let an operator do that is to let the serving half name a second
Secret. "serving" is true for the cache and absent for the writer; with
storage.s3.servingCredentialsSecret empty both halves get the one Secret, which
is what a bucket whose policy is written on identities rather than workloads
needs.
*/}}
{{- define "rainvector.storeEnv" -}}
{{- $root := .root -}}
{{- $credentials := $root.Values.storage.s3.credentialsSecret -}}
{{- if and .serving $root.Values.storage.s3.servingCredentialsSecret -}}
{{- $credentials = $root.Values.storage.s3.servingCredentialsSecret -}}
{{- end -}}
{{- if eq $root.Values.storage.backend "s3" }}
{{- with $root.Values.storage.s3.region }}
- name: AWS_REGION
  value: {{ . | quote }}
{{- end }}
{{- with $credentials }}
- name: AWS_ACCESS_KEY_ID
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: {{ $root.Values.storage.s3.accessKeyIDKey | quote }}
- name: AWS_SECRET_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ . | quote }}
      key: {{ $root.Values.storage.s3.secretAccessKeyKey | quote }}
{{- with $root.Values.storage.s3.sessionTokenKey }}
# Optional, and not because the chart is unsure of itself: a long-term access
# key pair has no session token to put in the Secret, and a Secret that omits
# what this deployment does not use is a correct Secret. Without optional the
# pod would refuse to start over an empty line it was never asked to fill.
- name: AWS_SESSION_TOKEN
  valueFrom:
    secretKeyRef:
      name: {{ $credentials | quote }}
      key: {{ . | quote }}
      optional: true
{{- end }}
{{- end }}
{{- end }}
{{- with $root.Values.extraEnv }}
{{- toYaml . }}
{{- end }}
{{- end -}}

{{/*
The volumes a cache needs with a read-only root filesystem: the store, where
the backend is a volume, and somewhere to write a temporary file, because a
payload is written before it is read back and verified (DESIGN.md 4.1:
download to a temporary file, read back and verify).
*/}}
{{- define "rainvector.volumes" -}}
- name: scratch
  emptyDir:
    sizeLimit: {{ .Values.workload.scratch.sizeLimit | quote }}
{{- if eq .Values.storage.backend "filesystem" }}
- name: store
  persistentVolumeClaim:
    claimName: {{ include "rainvector.storeClaimName" . | quote }}
{{- end }}
{{- end -}}

{{- define "rainvector.volumeMounts" -}}
- name: scratch
  mountPath: /tmp
{{- if eq .Values.storage.backend "filesystem" }}
- name: store
  mountPath: {{ .Values.storage.filesystem.mountPath | quote }}
{{- end }}
{{- end -}}

{{- define "rainvector.storeClaimName" -}}
{{- if .Values.storage.filesystem.claimName -}}
{{- .Values.storage.filesystem.claimName -}}
{{- else -}}
{{- printf "%s-store" (include "rainvector.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
What this chart refuses to render, and why. A chart that deploys two writers
to one store is not a cache with a problem but a cache that will not say it
has one: the second writer refuses its own lease, crash-loops, and is
reported as a failing pod while the forecasts stay current. Better to refuse
at install time (ADR 0003).
*/}}
{{- define "rainvector.validate" -}}
{{- if not (has .Values.storage.backend (list "filesystem" "s3")) -}}
{{- fail (printf "storage.backend is %p; the stores are filesystem and s3" .Values.storage.backend) -}}
{{- end -}}
{{- if eq .Values.storage.backend "filesystem" -}}
{{- if and (not .Values.workload.combined) (not (has "ReadWriteMany" .Values.storage.filesystem.accessModes)) -}}
{{- fail "a filesystem store run as two workloads has to be mounted by both, so storage.filesystem.accessModes has to include ReadWriteMany; a volume one node can mount means workload.combined: true, which runs one pod with both halves" -}}
{{- end -}}
{{- end -}}
{{- if and .Values.workload.combined (gt (int .Values.cache.replicas) 1) -}}
{{- fail "workload.combined puts the writer in every replica, so cache.replicas has to be 1" -}}
{{- end -}}
{{- if and .Values.ingress.enabled (eq (trimSuffix "/" .Values.ingress.path) "") -}}
{{- fail "ingress.path cannot be /: a cache answers its protocol beneath the prefix it was mounted at and answers /metrics and /readyz at the root of its own listener, so an Ingress rule matching / publishes the metrics of a cache to whoever finds the host — mount it at a path, which is what baseUrl already says it is served at" -}}
{{- end -}}
{{- if and .Values.ingress.enabled (not .Values.ingress.host) -}}
{{- fail "ingress.enabled with no ingress.host would publish a rule matching nothing" -}}
{{- end -}}
{{- if not (hasPrefix "https://" .Values.baseUrl) -}}
{{- fail "baseUrl has to name the https address this cache is published at; the containers bind 0.0.0.0, which the cache itself takes to mean it answers beyond the machine it runs on, and it refuses to publish documents that name an address it does not know (set baseUrl, or ingress.host and ingress.path, which say the same thing in the other language)" -}}
{{- end -}}
{{- if and .Values.ingress.enabled .Values.baseUrl (ne (trimSuffix "/" (default "" (.Values.baseUrl | urlParse).path)) (trimSuffix "/" .Values.ingress.path)) -}}
{{- fail (printf "baseUrl is served at %s while ingress.path is %s; the documents a cache publishes and the doors it answers at have to agree" (trimSuffix "/" (default "" (.Values.baseUrl | urlParse).path)) (trimSuffix "/" .Values.ingress.path)) -}}
{{- end -}}
{{- end -}}


{{/*
The writing half, as a container. Both halves are the same image and the same
store arguments, and differ in one word of the command line: which subcommand
they run. That is the whole of ADR 0003 inside a pod — the container that holds
the provider key listens on nothing, and the container that answers strangers
has no key to read.

It is a template rather than a file because it is either a pod of its own or a
second container in the cache pod, and those two shapes must not be able to
drift apart in their configuration. It renders a list item, so both call sites
are `include ... | nindent 8` under a containers: list.
*/}}
{{- define "rainvector.ingestContainer" -}}
- name: ingest
  image: {{ include "rainvector.image" . | quote }}
  imagePullPolicy: {{ .Values.image.pullPolicy }}
  args:
    - ingest
    {{- include "rainvector.storeArgs" . | nindent 4 }}
    - --api-url
    - {{ .Values.ingest.apiURL | quote }}
    {{- /* The word, quoted: YAML 1.1 reads a bare off as the boolean false,
    and the flag wants a string. */}}
    - --notifications
    - {{ .Values.ingest.notifications | quote }}
    {{- with .Values.ingest.pollInterval }}
    - --poll-interval
    - {{ . | quote }}
    {{- end }}
    {{- with .Values.ingest.keyFile }}
    - --key-file
    - {{ . | quote }}
    {{- end }}
    {{- /* One stable client id, named after the deployment rather than
    after any pod: the Notification Service replays the events of a
    session it recognises, keeps one session per name, and a pod name
    changes with every rollout — which is exactly when events get
    missed. Both workload shapes take the same default, so a rollout
    never derives the session from a pod. The name is a release initial
    plus a hash of where the cache is published, the release name and
    the namespace, because the MQTT protocol gives a session
    twenty-three characters at most and the fullname leaves no room for
    a namespace — two installs that share a release name in different
    namespaces, or the same pair in two clusters at different public
    addresses, would otherwise displace each other from the broker, one
    session kicking the other off at every reconnect. Two installs that
    share release, namespace AND public address cannot be told apart
    from inside a chart; those must override ingest.clientID (issue
    #51). Any explicit id must stay unique across every deployment that
    uses the broker, within the same twenty-three characters. */}}
    - --client-id
    - {{ default (printf "%s-%s-ingest" (regexFind "^[a-z0-9]{1,6}" .Release.Name | default "rv") (sha256sum (printf "%s/%s/%s" .Values.baseUrl .Release.Name .Release.Namespace) | trunc 8)) .Values.ingest.clientID | quote }}
  {{- $env := or (eq .Values.storage.backend "s3") .Values.ingest.apiKeySecret .Values.ingest.extraEnv }}
  {{- if and (eq .Values.ingest.notifications "knmi") .Values.ingest.notificationKeySecret }}
  {{- $env = true }}
  {{- end }}
  {{- if $env }}
  env:
    {{- include "rainvector.storeEnv" (dict "root" .) | nindent 4 }}
  {{- end }}
  {{- with .Values.ingest.apiKeySecret }}
  {{- /* The key the store was built from, and the only credential the writing
  half needs. The serving half has no such variable: a cache that answers
  strangers has no way to be told a key (ADR 0003). */}}
    - name: KNMI_OPEN_DATA_API_KEY
      valueFrom:
        secretKeyRef:
          name: {{ . | quote }}
          key: {{ $.Values.ingest.apiKeySecretKey | quote }}
  {{- end }}
  {{- if and (eq .Values.ingest.notifications "knmi") .Values.ingest.notificationKeySecret }}
    - name: KNMI_NOTIFICATION_SERVICE_KEY
      valueFrom:
        secretKeyRef:
          name: {{ .Values.ingest.notificationKeySecret | quote }}
          key: {{ .Values.ingest.notificationKeySecretKey | quote }}
  {{- end }}
  {{- with .Values.ingest.extraEnv }}
  {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- /* No probes, and that is the honest shape rather than an omission: this
  container listens on nothing, so there is no port to probe, and a scratch
  image has no command an exec probe could run. Its health is what it
  publishes, which is counted at the cache's /metrics; a writer that stopped
  writing is visible there long before anyone looks at a pod. */}}
  volumeMounts:
    {{- include "rainvector.volumeMounts" . | nindent 4 }}
  securityContext:
    {{- toYaml .Values.securityContext | nindent 4 }}
  {{- with .Values.ingest.resources }}
  resources:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end -}}
