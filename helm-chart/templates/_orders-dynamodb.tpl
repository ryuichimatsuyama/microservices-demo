{{- /*
注文・決済・配送の記録をDynamoDBに置くときの設定。認証情報はEKS Pod Identityから受け取る。
*/ -}}
{{- define "ordersDynamodbEnv" -}}
- name: ORDERS_TABLE
  value: {{ .Values.ordersDynamodb.table | quote }}
- name: AWS_REGION
  value: {{ required "ordersDynamodb.region is required" .Values.ordersDynamodb.region | quote }}
{{- end }}

{{- /* 認証情報はノード内の窓口から受け取るため、istio-proxyを通さない */ -}}
{{- define "ordersDynamodbAnnotations" -}}
{{- if .Values.ordersDynamodb.table -}}
traffic.sidecar.istio.io/excludeOutboundIPRanges: 169.254.170.23/32
{{- end }}
{{- end }}
