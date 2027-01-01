{{- /*
istio-proxyのCPUの要求。混雑時はアプリより多く使うサービスもあり、小さいままだと、
混んだノードに詰め込まれ、CPUの取り合いでも不利になる。
1つでも指定すると既定値がすべて外れるため、残りも既定と同じ値を書く。
*/ -}}
{{- define "istioProxyResources" -}}
{{- with .proxyCpu }}
sidecar.istio.io/proxyCPU: {{ . | quote }}
sidecar.istio.io/proxyMemory: 64Mi
sidecar.istio.io/proxyCPULimit: "2"
sidecar.istio.io/proxyMemoryLimit: 1Gi
{{- end }}
{{- end }}
