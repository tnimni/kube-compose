{{- define "lookup.existingPassword" -}}
{{- $s := lookup "v1" "Secret" .Release.Namespace "lookup-db" -}}
{{- if $s -}}{{ index $s.data "password" | b64dec }}{{- else -}}generated{{- end -}}
{{- end -}}
