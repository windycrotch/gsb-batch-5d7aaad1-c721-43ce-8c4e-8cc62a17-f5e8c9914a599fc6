package jobsdb

import "time"

// SetRetryConfigForTest overrides retry/backoff configuration. Intended for tests
// that need deterministic, short backoff windows.
func (jd *HandleT) SetRetryConfigForTest(maxRetries int, base, max time.Duration) {
	jd.maxRetryNumber = maxRetries
	jd.retryBackoffBase = base
	jd.retryBackoffMax = max
}

// GetDatasetsForTest exposes the in-memory dataset list for test teardown and
// direct table access. Production code must use the lifecycle methods instead.
func (jd *HandleT) GetDatasetsForTest() []DataSetForTest {
	jd.dsMigrationLock.RLock()
	defer jd.dsMigrationLock.RUnlock()
	out := make([]DataSetForTest, 0, len(jd.datasetList))
	for _, ds := range jd.datasetList {
		out = append(out, DataSetForTest{
			JobTable:       ds.JobTable,
			JobStatusTable: ds.JobStatusTable,
			Index:          ds.Index,
		})
	}
	return out
}

// DataSetForTest is the externally visible copy of an internal dataset descriptor.
type DataSetForTest struct {
	JobTable       string
	JobStatusTable string
	Index          string
}
