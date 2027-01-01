{{- /*
同じサービスのPodを別々のAZに分け、ノードが1台止まってもサイトが止まらないようにする。
新しい版の中だけで数えるため、版ごとに付くラベルをmatchLabelKeysで渡す。
*/ -}}
{{- define "topologySpread" -}}
{{- if and .root.Values.topologySpread.enabled (gt (int .service.replicas) 1) }}
topologySpreadConstraints:
- maxSkew: 1
  # 1つのAZしか使えないときは、別のAZにノードができるまで待つ
  minDomains: 2
  topologyKey: topology.kubernetes.io/zone
  whenUnsatisfiable: DoNotSchedule
  labelSelector:
    matchLabels:
      app: {{ .service.name }}
  matchLabelKeys:
  - {{ .hashLabel | default "pod-template-hash" }}
# 増えたPodが1つのノードに集まると、そこだけCPUを使い切る。できるだけ分けるが、ノードは増やさない
- maxSkew: 1
  topologyKey: kubernetes.io/hostname
  whenUnsatisfiable: ScheduleAnyway
  labelSelector:
    matchLabels:
      app: {{ .service.name }}
  matchLabelKeys:
  - {{ .hashLabel | default "pod-template-hash" }}
{{- end }}
{{- end }}
