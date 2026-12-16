{{- /* Short description of a waiting card in fleet lists and post-call briefings (data: VoiceCard). */ -}}
{{- if eq .Kind "private" -}}private card on phone
{{- else if eq .Kind "question" -}}question{{with .Text}}: {{output .}}{{end}}
{{- else if eq .Kind "plan" -}}plan approval on phone
{{- else if eq .Kind "permission" -}}permission ({{.Tool}}) on phone
{{- else if eq .Kind "screen" -}}terminal dialog on phone
{{- else -}}waiting on phone
{{- end -}}
