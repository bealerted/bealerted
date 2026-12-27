# Helm chart of bealerted

Open source alerting for Prometheus, VictoriaMetrics, VictoriaLogs and Loki, with its companion programs:
[bealerted](https://bealerted.github.io). It needs Kubernetes 1.25 or later.

```sh
helm install bealerted oci://ghcr.io/bealerted/charts/bealerted --values values.yaml
```

The version of the chart is the one of the programs that it installs. bealerted is installed by default, and
`ba-dashboard`, `ba-display`, `ba-incident`, `ba-status`, `ba-inventory` and `ba-action` only with `enabled: true`.
Each one needs its `config`, the text of its configuration file:

```yaml
bealerted:
  config: |
    datasources:
      - { name: metrics, type: prometheus, url: "http://prometheus.monitoring:9090" }
    route: { receiver: team }
    receivers: [{ name: team }]
ba-dashboard:
  enabled: true
  config: |
    servers: [{ name: main, url: "http://bealerted:8880" }]
```

- [Documentation](https://bealerted.github.io/docs/helm.html): secrets, passwords, several instances, upgrades.
- [All the settings](https://github.com/bealerted/bealerted/blob/main/charts/bealerted/values.yaml), also with
  `helm show values oci://ghcr.io/bealerted/charts/bealerted`.
