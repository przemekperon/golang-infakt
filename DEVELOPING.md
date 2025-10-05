# Development Guide

## Project Overview

Go client library for the InFakt API v3 (Polish invoicing service). Flat package structure under `github.com/przemekperon/golang-infakt`.

## Build & Run Commands

```bash
go build ./...          # build all packages
go test ./...           # run all tests
go test -run TestName   # run a single test by name
go vet ./...            # static analysis
```

## Architecture

- Single `infakt` package (flat structure, no sub-packages)
- `Client` struct with service fields (Invoices, Clients, Products, BankAccounts, VatRates)
- Each resource is a separate `*Service` type with CRUD methods
- All methods accept `context.Context` as first parameter
- Zero external dependencies (pure stdlib)
- API authentication via `X-inFakt-ApiKey` header
- Base URL: `https://api.infakt.pl/v3`
