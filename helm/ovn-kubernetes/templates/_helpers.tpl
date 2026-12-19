{{/*
Check if namespace spec is needed or not
- if namespace doesn't exist, return "true"
- if namespace exists but not managed by Helm, return "true", otherwise the namespace will be deleted
*/}}
{{- define "needNamespace" -}}
{{- $ns := lookup "v1" "Namespace" "" . }}
{{- if not $ns }}
{{- print "true" }}
{{- else }}
{{- $managedBy := get $ns.metadata.labels "app.kubernetes.io/managed-by" }}
  {{- if eq $managedBy "Helm" }}
    {{- print "true" }}
  {{- else }}
    {{- print "false" }}
  {{- end }}
{{- end }}
{{- end }}

{{/*
Generate image
*/}}
{{- define "getImage" -}}
  {{- $image := "" }}
  {{- if and (ne .Values.global.image.repository "") (ne .Values.global.image.tag "") }}
    {{- $image = printf "%s:%s" .Values.global.image.repository .Values.global.image.tag }}
  {{- else if and (ne .Values.image.repository "") (ne .Values.image.tag "") }}
    {{- $image = printf "%s:%s" .Values.image.repository .Values.image.tag }}
  {{- end }}
    {{- if eq $image "" }}
      {{ fail "image not found" }}
    {{- else }}
      {{- print $image }}
    {{- end }}
{{- end }}

{{/*
Generate DPU image
*/}}
{{- define "getDPUImage" -}}
  {{- $image := "" }}
  {{- if and (ne .Values.global.dpuImage.repository "") (ne .Values.global.dpuImage.tag "") }}
    {{- $image = printf "%s:%s" .Values.global.dpuImage.repository .Values.global.dpuImage.tag }}
  {{- else if and (ne .Values.dpuImage.repository "") (ne .Values.dpuImage.tag "") }}
    {{- $image = printf "%s:%s" .Values.dpuImage.repository .Values.dpuImage.tag }}
  {{- end }}
    {{- if eq $image "" }}
      {{ fail "dpu image not found" }}
    {{- else }}
      {{- print $image }}
    {{- end }}
{{- end }}

{{/*
Output "yes" if enableSsl is true, otherwise "no".

This toggle no longer controls SSL on the OVN NB/SB DB connections (those are
local unix sockets in IC mode); it now only gates whether `--nb-client-*` flags
are passed to ovnkube binaries that run the Egress IP gRPC health-check, which
reuses these NB cert paths.
*/}}
{{- define "isSslEnabled" -}}
{{- $sslEnabled := hasKey .Values.global "enableSsl" | ternary .Values.global.enableSsl false }}
{{- if eq $sslEnabled true }}
  {{- print "yes" }}
{{- else }}
  {{- print "no" }}
{{- end }}
{{- end }}

{{/*
Output "yes" if unprivilegedMode is true, otherwise "no"
*/}}
{{- define "isUnprivilegedMode" -}}
{{- $unprivilegedMode := hasKey .Values.global "unprivilegedMode" | ternary .Values.global.unprivilegedMode false }}
{{- if eq $unprivilegedMode true }}
  {{- print "yes" }}
{{- else }}
  {{- print "no" }}
{{- end }}
{{- end }}

{{/*
Create dockerconfigjson to access container registry
*/}}
{{- define "dockerconfigjson" -}}
{{- printf "{\"auths\": {\"%s\": {\"auth\": \"%s\"}}}" .registry .auth }}
{{- end }}

{{/* The Pod relay uses the rotating OVN node identity. Keep it off on DPUs. */}}
{{- define "podWatchRelayEnabled" -}}
{{- if and .Values.global.enableOvnKubeIdentity (hasKey .Values.global "enablePodWatchRelay" | ternary .Values.global.enablePodWatchRelay true) -}}
true
{{- end -}}
{{- end -}}
