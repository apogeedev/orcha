// Package testversion holds a single counter mutated by orcha self-test
// dogfood runs. `orcha test-version` prints Index; the self-test harness
// files a bd task asking a programmer agent to increment this by 1 and
// verifies the change end-to-end.
package testversion

const Index = 7
