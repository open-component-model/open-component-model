package store_test

import (
	"testing"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
)

// The Test_Integration_ tests of this package run against a PostgreSQL container that
// they share; each has a database of its own. They are skipped with -short.
func TestMain(m *testing.M) {
	storetest.Main(m)
}
