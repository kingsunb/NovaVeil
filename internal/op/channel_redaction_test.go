package op

import (
	"testing"

	"github.com/kingsunb/NovaVeil/internal/model"
	"github.com/stretchr/testify/require"
)

func TestRestoreRedactedCustomHeaders(t *testing.T) {
	existing := []model.CustomHeader{{HeaderKey: "X-Api-Key", HeaderValue: "real-secret"}}
	restored, err := restoreRedactedCustomHeaders([]model.CustomHeader{
		{HeaderKey: "x-api-key", HeaderValue: model.RedactedSecret},
		{HeaderKey: "x-new", HeaderValue: "new-value"},
	}, existing)
	require.NoError(t, err)
	require.Equal(t, "real-secret", restored[0].HeaderValue)
	require.Equal(t, "new-value", restored[1].HeaderValue)
}

func TestRestoreRedactedCustomHeadersMissingOriginal(t *testing.T) {
	_, err := restoreRedactedCustomHeaders([]model.CustomHeader{
		{HeaderKey: "x-api-key", HeaderValue: model.RedactedSecret},
	}, nil)
	require.Error(t, err)
}
