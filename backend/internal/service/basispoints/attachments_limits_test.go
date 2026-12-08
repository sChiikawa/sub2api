package basispoints

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeImagesConfigurableByteLimits(t *testing.T) {
	_, data := nativeTestURL(t)
	padded := make([]byte, 600<<10)
	copy(padded, data)
	url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(padded)

	_, err := PrepareNativeImagesWithLimits(nativeTestRequest(t, url, url), 20, 1, 1)
	require.ErrorContains(t, err, "1 MiB request limit")
	plan, err := PrepareNativeImagesWithLimits(nativeTestRequest(t, url, url), 20, 1, 2)
	require.NoError(t, err)
	require.True(t, plan.HasImages())

	large := make([]byte, 3<<19)
	copy(large, data)
	largeURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(large)
	_, err = PrepareNativeImagesWithLimits(nativeTestRequest(t, largeURL), 20, 1, 2)
	require.ErrorContains(t, err, "1 MiB")
	_, err = PrepareNativeImagesWithLimits(nativeTestRequest(t, largeURL), 20, 2, 2)
	require.NoError(t, err)

	t.Run("non-positive limits keep the defaults", func(t *testing.T) {
		padded := make([]byte, 17<<20)
		copy(padded, data)
		url := "data:image/png;base64," + base64.StdEncoding.EncodeToString(padded)
		_, err := PrepareNativeImagesWithLimits(nativeTestRequest(t, url, url), 0, 0, 0)
		require.ErrorContains(t, err, "32 MiB")
	})
}
