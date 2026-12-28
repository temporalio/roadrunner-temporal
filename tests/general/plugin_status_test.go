package tests

import (
	"testing"

	"tests/helpers"
)

func TestTemporalCheckStatus(t *testing.T) {
	_ = helpers.NewTestServer(t, "../configs/.rr-status.yaml")

	assertStatusOK(t, "http://127.0.0.1:35544/health?plugin=temporal")
	assertStatusOK(t, "http://127.0.0.1:35544/ready?plugin=temporal")
}
