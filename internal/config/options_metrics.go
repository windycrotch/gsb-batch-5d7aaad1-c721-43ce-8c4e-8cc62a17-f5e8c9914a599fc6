package config

// metricsOptions: options for the Prometheus endpoint (rfc GHA-008, GHA-013).
func metricsOptions() []option {
	return []option{
		mk("metrics.listen", kString, "", "Address for the Prometheus endpoint (/metrics, plus /healthz and /readyz), e.g. 127.0.0.1:9464. Empty disables. Binding a public address exposes runner/job counts per profile; prefer localhost or a firewalled port.",
			func() (func(*Config, string) error, func(*Config) string) {
				return str(func(c *Config) *string { return &c.Metrics.Listen })
			}).root(),
		mk("metrics.runLabels", kBool, "false", "Add workflow_run_id, job_id and event to every runbox_runner_* and runner_container_* series, so no join with runbox_runner_job_info is needed. No extra series in the daemon (a runner runs one job), but it changes the label set of all runner series (recording rules and dashboards matching exact label sets) and an idle runner's series restart when it picks up its job (rfc GHA-013).",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Metrics.RunLabels })
			}).root(),
		mk("metrics.legacyNames", kBool, "true", "Also serve every metric under its name before 1.0.0 (runbox_* next to runbox_*), so dashboards, alerts and recording rules keep working while they are moved over. Doubles the scrape size. Default true through 1.x; removed in 2.0.0 (rfc RBX-001).",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Metrics.LegacyNames })
			}).root(),
		mk("metrics.exemplars", kBool, "true", "Attach an exemplar {workflow_run_id, runner, event} to every observation of the job histograms (runbox_job_*, job_container_*, job_duration/queue, runner_startup/prep): which run is behind a bucket, no extra series. Served in the OpenMetrics format when the scraper asks for it (Prometheus stores them with --enable-feature=exemplar-storage, others ignore them). false: plain text format only, as before 0.10.0. Note: OpenMetrics writes le=\"16.0\" where text has le=\"16\"; Prometheus stores what it gets, so its _bucket series start anew once (histogram_quantile / sum by (le) unaffected).",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Metrics.Exemplars })
			}).root(),
		mk("metrics.nativeHistograms", kBool, "false", "Also expose every histogram as a Prometheus native histogram (sparse buckets, ~9% wide), in the protobuf format only. The classic _bucket/_sum/_count series stay as they are, so text scrapers (vmagent, Vector, curl) see no change. Prometheus 3.8+: scrape_native_histograms: true in the scrape config (2.40-3.7: --enable-feature=native-histograms); keep the classic series with always_scrape_classic_histograms: true.",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Metrics.NativeHistograms })
			}).root(),
		mk("metrics.perRun.enabled", kBool, "false", "Also export the per-job histograms per workflow run: runbox_run_job_* (and run_job_container_*) with workflow_run_id and event labels, next to the unchanged runbox_job_* ones. High cardinality: ~85 series per job (~2 KiB daemon memory, ~18 KiB of /metrics); Prometheus keeps scraped series for its own retention regardless of metrics.perRun.ttl. Off by default (rfc GHA-013).",
			func() (func(*Config, string) error, func(*Config) string) {
				return boolean(func(c *Config) *bool { return &c.Metrics.PerRun.Enabled })
			}).root(),
		mk("metrics.perRun.ttl", kDuration, "24h", "How long a job's per-run series stay exported after the job ended (daemon memory and scrape size only). Kept across daemon restarts.",
			func() (func(*Config, string) error, func(*Config) string) {
				return dur(func(c *Config) *Duration { return &c.Metrics.PerRun.TTL })
			}).root(),
		mk("metrics.perRun.maxRuns", kInt, "2000", "Safety cap on workflow runs kept in the per-run histograms; the oldest (by last finished job) are dropped first, with a log line.",
			func() (func(*Config, string) error, func(*Config) string) {
				return integer(func(c *Config) *int { return &c.Metrics.PerRun.MaxRuns })
			}).minimum(1).root(),
	}
}
