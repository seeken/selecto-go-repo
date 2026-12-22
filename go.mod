module github.com/seeken/selecto-go-repo

go 1.26.0

toolchain go1.26.12

require (
	github.com/jackc/pgx/v5 v5.10.0
	github.com/seeken/selecto-go v0.3.1-0.20261211185027-b788e9beb9ec
	github.com/seeken/selecto-go-updato v0.1.0
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/text v0.41.0 // indirect
)

replace (
	github.com/seeken/selecto-go => ../selecto-go
	github.com/seeken/selecto-go-updato => ../selecto-go-updato
)
