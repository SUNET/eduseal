package metric

import (
	"eduseal/pkg/logger"
	"eduseal/pkg/model"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewDisabled(t *testing.T) {
	// common.metric.enabled is false and has no address or timeout.
	client, err := New(t.Context(), &model.Cfg{}, "test", logger.NewSimple("test"))
	require.NoError(t, err)

	assert.Nil(t, client.Provider, "a disabled meter has no provider that could export")

	counter, err := client.Int64Counter("pdf_seal_counter")
	require.NoError(t, err, "handlers create counters on a disabled meter too")

	assert.NotPanics(t, func() { counter.Add(t.Context(), 1) })
}
