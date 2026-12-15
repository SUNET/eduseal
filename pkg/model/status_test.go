package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestProbesCheck(t *testing.T) {
	healthy := &Probe{Name: "kv", Healthy: true, LastCheckedTS: time.Now()}
	unhealthy := &Probe{Name: "queue", Healthy: false}

	t.Run("all probes healthy", func(t *testing.T) {
		reply := Probes{healthy, healthy}.Check("apigw")

		assert.Equal(t, "STATUS_OK_apigw", reply.Data.Status)
		assert.Len(t, reply.Data.Probes, 2)
		assert.Equal(t, "apigw", reply.Data.ServiceName)
	})

	t.Run("one unhealthy probe fails the service", func(t *testing.T) {
		reply := Probes{healthy, unhealthy}.Check("apigw")

		assert.Equal(t, "STATUS_FAIL_apigw", reply.Data.Status)
		assert.Len(t, reply.Data.Probes, 2)
	})

	t.Run("missing probe fails the service", func(t *testing.T) {
		reply := Probes{healthy, nil}.Check("apigw")

		assert.Equal(t, "STATUS_FAIL_apigw", reply.Data.Status)
		assert.Len(t, reply.Data.Probes, 1)
	})

	t.Run("no probes", func(t *testing.T) {
		reply := Probes(nil).Check("apigw")

		assert.Equal(t, "STATUS_OK_apigw", reply.Data.Status)
		assert.Empty(t, reply.Data.Probes)
	})
}

func TestProbeStore(t *testing.T) {
	t.Run("empty store returns nil", func(t *testing.T) {
		assert.Nil(t, (&ProbeStore{}).Load())
	})

	t.Run("load returns the stored probe", func(t *testing.T) {
		store := &ProbeStore{}
		probe := &Probe{Name: "kv"}
		store.Store(probe)

		assert.Same(t, probe, store.Load())
	})
}
