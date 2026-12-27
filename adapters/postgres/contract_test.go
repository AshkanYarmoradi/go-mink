package postgres

import (
	"testing"

	"go-mink.dev/testing/adaptertest"
)

func TestEventStoreContract(t *testing.T) {
	adaptertest.AssertEventStore(t, setupIntegrationTest(t))
}
