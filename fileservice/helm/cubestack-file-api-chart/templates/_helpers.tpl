{{/*
Expand the name of the chart.
*/}}
{{- define "cubestack-file-api-chart.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name. Truncated at 63 chars because some
Kubernetes name fields are limited to this (by the DNS naming spec).
*/}}
{{- define "cubestack-file-api-chart.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "cubestack-file-api-chart.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create the name of the service account.
*/}}
{{- define "cubestack-file-api-chart.serviceAccountName" -}}
{{- include "cubestack-file-api-chart.fullname" . }}
{{- end }}

{{/*
Labels stamped on every object.
*/}}
{{- define "cubestack-file-api-chart.labels" -}}
app.kubernetes.io/name: {{ include "cubestack-file-api-chart.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ include "cubestack-file-api-chart.chart" . }}
{{- end }}

{{/*
The subset the pod selector, Service selector and NetworkPolicy podSelector must
agree on. Kept apart from the labels above because a Deployment's selector is
immutable across upgrades.
*/}}
{{- define "cubestack-file-api-chart.selectorLabels" -}}
app.kubernetes.io/name: {{ include "cubestack-file-api-chart.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Cluster-scoped names cannot be namespaced, so releases with the same name in
different namespaces would collide; the namespace hash keeps them apart inside
the 63-char DNS limit.
*/}}
{{- define "cubestack-file-api-chart.clusterRoleName" -}}
{{- $nsHash := .Values.namespace | sha256sum | trunc 8 -}}
{{- printf "%s-%s-cluster-role" (include "cubestack-file-api-chart.fullname" . | trunc 40 | trimSuffix "-") $nsHash | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{- define "cubestack-file-api-chart.clusterRoleBindingName" -}}
{{- $nsHash := .Values.namespace | sha256sum | trunc 8 -}}
{{- printf "%s-%s-cluster-role-binding" (include "cubestack-file-api-chart.fullname" . | trunc 33 | trimSuffix "-") $nsHash | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
User-supplied extra environment variables, rendered ahead of the ones the chart
derives from its values.
*/}}
{{- define "cubestack-file-api-chart.env" -}}
{{- if .Values.env }}
{{- range $key, $value := .Values.env }}
- name: {{ $key }}
  value: {{ $value | quote }}
{{- end }}
{{- end }}
{{- end }}
