{{- define "bambuctl.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "bambuctl.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "bambuctl.labels" -}}
{{ include "bambuctl.selectorLabels" . }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "bambuctl.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}

{{- define "bambuctl.secretName" -}}
{{- .Values.secret.existingSecret | default (include "bambuctl.fullname" .) -}}
{{- end -}}

{{/* config.yaml: the values' config with what the chart decides. */}}
{{- define "bambuctl.config" -}}
{{- $c := deepCopy .Values.config -}}
{{- $serve := $c.serve | default dict -}}
{{- $_ := set $serve "listen" ":8080" -}}
{{- $_ := set $serve "data_dir" "/data" -}}
{{- $_ := set $c "serve" $serve -}}
{{- $slicer := $c.slicer | default dict -}}
{{- $_ := set $slicer "path" "/slicer/current/bin/bambu-studio" -}}
{{- $_ := set $c "slicer" $slicer -}}
{{- toYaml $c -}}
{{- end -}}


{{/* validate stops the install when a value serve cannot start without is missing. */}}
{{- define "bambuctl.validate" -}}
{{- $c := .Values.config -}}
{{- if not $c.host -}}{{- fail "config.host(プリンタの IP アドレス)を入れてください" -}}{{- end -}}
{{- if not (regexMatch "^https?://" (($c.serve).base_url | default "")) -}}{{- fail "config.serve.base_url(画面の URL。例: http://bambuctl.lan)を入れてください" -}}{{- end -}}
{{- if not ((($c.serve).auth).allowed_users) -}}{{- fail "config.serve.auth.allowed_users(画面にログインしてよい GitHub のユーザー名)を入れてください" -}}{{- end -}}
{{- if not (and .Values.slicer.version .Values.slicer.url .Values.slicer.sha256) -}}{{- fail "slicer.version・slicer.url・slicer.sha256(取ってくる Bambu Studio)を入れてください。scripts/slicer-release.sh が出します" -}}{{- end -}}
{{- if not .Values.secret.existingSecret -}}
{{- range $k := list "BAMBU_ACCESS_CODE" "GITHUB_CLIENT_ID" "GITHUB_CLIENT_SECRET" "BAMBUCTL_SESSION_KEY" -}}
{{- if not (index $.Values.secret.values $k) -}}{{- fail (printf "secret.values.%s を入れるか、secret.existingSecret に Secret の名前を書いてください" $k) -}}{{- end -}}
{{- end -}}
{{- if lt (len .Values.secret.values.BAMBUCTL_SESSION_KEY) 32 -}}{{- fail "secret.values.BAMBUCTL_SESSION_KEY は 32 文字以上にしてください" -}}{{- end -}}
{{- end -}}
{{- end -}}
