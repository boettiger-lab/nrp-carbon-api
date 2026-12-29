# NRP Carbon API

A lightweight Go service that estimates the carbon footprint of LLM inference
on the [National Research Platform (NRP) Nautilus](https://nrp.ai) Kubernetes cluster.

**Live dashboard:** <https://carbon-api.nrp-nautilus.io>

## Credits

This project is based upon the original [NRP LLM Dashboard](https://nrp.ai/llm-status/) from [@ZihaoZhou], source repository: https://github.com/ZihaoZhou/nautilus-llm-status.

## How it works

1. **GPU power** is read from [NVIDIA DCGM Exporter](https://github.com/NVIDIA/dcgm-exporter)
   metrics already collected by the cluster's Prometheus instance.
2. **Token throughput** and speed are read from vLLM's built-in Prometheus metrics.
3. **Grid carbon intensity** is looked up from each node's `topology.kubernetes.io/zone`
   label using [EPA eGRID2023](https://www.epa.gov/egrid) subregion averages
   (see `internal/grid/grid.go`).

Results are grouped by model, with one row for each site and GPU type the model runs on,
so the effects of hardware and location can be compared. The service keeps seven days of
five-minute steps in memory (`internal/fleet`) and refills them from Prometheus at startup.

Carbon = Energy x Grid Intensity. See the
[Methodology](https://carbon-api.nrp-nautilus.io/methodology) page for full details.

## Running locally

```bash
export PROMETHEUS_URL=https://prometheus.nrp-nautilus.io
go run ./cmd
# → http://localhost:8080
```

## Deploying to NRP

Build and push the container image, then apply the Kubernetes manifests:

```bash
docker build -t ghcr.io/boettiger-lab/carbon-api:latest .
docker push ghcr.io/boettiger-lab/carbon-api:latest
kubectl apply -f k8s/deployment.yaml
kubectl -n biodiversity rollout restart deployment/carbon-api
```

## API

| Endpoint | Description |
|---|---|
| `GET /api/v1/models` | Every model with its sites and hardware: live figures and 24-hour and 7-day averages |
| `GET /api/v1/timeseries?model=<name>&range=24h\|7d` | History of one model, one line per site and GPU type; the whole fleet without `model` |
| `GET /api/v1/carbon` | Current metrics as a flat list, one entry per model, site and GPU type |
| `GET /api/v1/carbon/timeseries?range=24h\|7d` | Cluster-wide CO2 and power time series |
| `GET /healthz` | Health check |

Prometheus keeps about seven days, so `range=30d` on the last series returns seven.

## License

[BSD 2-Clause](LICENSE)
