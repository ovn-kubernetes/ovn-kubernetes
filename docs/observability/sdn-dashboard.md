---
description: Pre-built Grafana dashboards for monitoring OVN-Kubernetes cluster networking.
---

# SDN Dashboards

This helm chart installs the dashboards for ovn-kubernetes. The dashboards are installed for the following SDN components:
  - OVN Host / Controller
  - Host / OVS
  - OVN K8S / Node Agent
  - OVN K8S / Cluster Manager

## Values

<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>global.enableDPUDashboards</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Displays DPU panels in the dashboards if set to true</td>
		</tr>
		<tr>
			<td>global.namespace</td>
			<td>string</td>
			<td><pre lang="json">
"monitoring"
</pre>
</td>
			<td>Namespace where the dashboards are installed. Same as the namespace where prometheus and grafana are installed.</td>
		</tr>
	</tbody>
</table>



Before installing this Helm chart, Prometheus and Grafana must be installed.

## Installing prometheus-grafana helm chart

The [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack) helm chart installs prometheus and grafana.
On a new cluster without a CNI, install OVN-Kubernetes first with
`monitoring.enableServiceMonitor=false` (the default). The monitoring chart's
pre-install admission Job requires working pod networking, so wait until the
nodes report `Ready` before installing it, for example with
`kubectl wait --for=condition=Ready nodes --all --timeout=5m`.

```
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts
helm install kube-prometheus-stack prometheus-community/kube-prometheus-stack -n monitoring --create-namespace
```

By default this chart installs additional, dependent charts:
- [prometheus-community/kube-state-metrics](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-state-metrics)
- [prometheus-community/prometheus-node-exporter](https://github.com/prometheus-community/helm-charts/tree/main/charts/prometheus-node-exporter)
- [grafana/grafana](https://github.com/grafana/helm-charts/tree/main/charts/grafana)

From the repository root, install the dashboards in the same namespace:

```
helm install sdn-dashboard helm/sdn-dashboard -n monitoring
```

After installing kube-prometheus-stack, upgrade OVN-Kubernetes with
`monitoring.enableServiceMonitor=true` to create the ServiceMonitors needed for
metric scraping. Preserve the installed release's values during the upgrade
(for example, use `--reuse-values` with `helm upgrade`). The chart's default
ServiceMonitor label,
`release: kube-prometheus-stack`, matches the Prometheus release name used above.

Known issue: the chart's `ovnkube-cluster-manager-prometheus-discovery`
Service selects pods labeled `name: ovnkube-cluster-manager`, but the
control-plane pod is labeled `name: ovnkube-control-plane`. The Service has no
endpoints, so the OVN K8S / Cluster Manager dashboard stays empty. Until the
chart is fixed, patch the selector after each OVN-Kubernetes install or
upgrade:

```
kubectl -n ovn-kubernetes patch service ovnkube-cluster-manager-prometheus-discovery --type merge -p '{"spec":{"selector":{"name":"ovnkube-control-plane"}}}'
```

## Port Forwarding to access Grafana and Prometheus UI

```
kubectl -n monitoring port-forward deployment/kube-prometheus-stack-grafana 3000:3000

kubectl -n monitoring port-forward prometheus-kube-prometheus-stack-prometheus-0 9090:9090
```

These commands listen only on `localhost`. To open the UIs from another
machine, use an SSH tunnel to the host running `kubectl` (for example,
`ssh -L 3000:localhost:3000 -L 9090:localhost:9090 <user>@<host>`) instead of
binding the ports to all addresses.

### Credentials to access the dashboard

Username: `admin`

Password: `prom-operator`
