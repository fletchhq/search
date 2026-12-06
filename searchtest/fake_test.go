package searchtest_test

import (
	"testing"

	"fletch.page/search"
	"fletch.page/search/searchtest"
)

func TestFakeEngineContract(t *testing.T) {
	searchtest.RunEngineContract(t, func(t *testing.T) search.Engine {
		t.Helper()
		e := searchtest.NewFakeEngine()
		t.Cleanup(func() { _ = e.Close() })
		return e
	})
}
