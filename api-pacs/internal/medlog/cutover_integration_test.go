//go:build integration

package medlog

// Legacy integration tag documentation for A7.4 cutover.
// Prefer //go:build cutover_pg + cutover_pg.sh / the postgres-cutover CI job,
// which runs against an isolated disposable Postgres with synthetic fixtures
// and does not require Elasticsearch.
//
// Remaining gaps that still need the full MedLog integration.sh harness
// (Postgres + ES): end-to-end clinical MedLog shipping and ES indexing.
func cutoverIntegrationGapsDocumented() {}
