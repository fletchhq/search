package searchtest_test

import (
	"testing"

	"github.com/fletchhq/search"
	"github.com/fletchhq/search/searchtest"
)

func TestFakeEngineContract(t *testing.T) {
	searchtest.RunEngineContract(t, func(t *testing.T) search.Engine {
		t.Helper()
		e := searchtest.NewFakeEngine()
		t.Cleanup(func() { _ = e.Close() })
		return e
	})
}
