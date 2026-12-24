# NetGeX Grafana Cloud Telemetry Example

This example demonstrates how to use the NetGeX telemetry system with Grafana Cloud:
- **Grafana Tempo** for distributed tracing
- **Grafana Prometheus** for metrics
- **Grafana Dashboard** for visualization

## Prerequisites

You need a Grafana Cloud account and API key to run this example. Get one at [grafana.com](https://grafana.com/products/cloud/).

## Running the Example

### 1. Set Your Grafana Cloud API Key

Set it with the ID of your instance, in base64, as an environment variable:

```bash
export GRAFANA_CLOUD_API_KEY="$(printf '%s' "$INSTANCE_ID:$TOKEN" | base64 | tr -d '\n')"
```

### 2. Start Local Grafana (Optional)

If you want to view your Grafana Cloud data locally:

```bash
docker compose up -d
```

This will start:
- Grafana: http://localhost:3000

### 3. Run the Example App

Run the example app directly:

```bash
go run app.go
```

The app will:
- Generate traces and send them to Grafana Tempo via OTLP
- Send metrics to Grafana Prometheus via OTLP
- Serve profiles with pprof

## Endpoints

The app uses non-standard ports to avoid conflicts:
- HTTP API: http://localhost:8083
- gRPC: localhost:50053
- Metrics: http://localhost:9094/metrics
- pprof: http://localhost:6063/debug/pprof

## Exploring the Data

### Grafana Cloud
1. Log in to your Grafana Cloud instance
2. Navigate to Explore to view:
   - Traces in Tempo
   - Metrics in Prometheus

### Local Grafana (if using)
1. Open Grafana at http://localhost:3000
2. The Grafana Cloud data sources should be pre-configured
3. Navigate to Explore to view your data

## Configuration

The example app uses the NetGeX configuration system. You can override settings using environment variables:

```bash
SERVICE_NAME=my-cloud-app ENVIRONMENT=staging go run app.go
```

### Important Environment Variables

- `GRAFANA_CLOUD_API_KEY`: base64 of `<instance ID>:<token>` (required)
- `TRACING_ENDPOINT`: the OTLP address of your stack
- `METRICS_ENDPOINT`: the same address

See `app.go` for the default configuration and available settings.

## Grafana Cloud Regions

The default address is the one of a US region. Take that of your stack from its
"OpenTelemetry" page in Grafana Cloud.
