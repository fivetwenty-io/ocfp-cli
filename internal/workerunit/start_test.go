package workerunit

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// TestNewService_RefusesTheTestRootInARelease shows that the service
// that installs the worker refuses to start when the binary trusts the
// public test root and carries a release version. It answers with the
// registered code and a reason, and returns no service.
func TestNewService_RefusesTheTestRootInARelease(t *testing.T) {
	t.Parallel()

	svc, err := newService(nil, func() error { return sigchain.CheckRelease(true, "v0.6.0") })
	require.Error(t, err)
	assert.Nil(t, svc)
	assert.Equal(t, sigchain.CodeTestRootsInRelease, enroll.CodeOf(err))
	assert.Contains(t, enroll.ServiceCodes, enroll.CodeOf(err), "the code is one of the service's registered codes")
	assert.True(t, strings.Contains(err.Error(), "v0.6.0") && strings.Contains(err.Error(), "ocfp_testroots"), err.Error())
	assert.Equal(t, 1, ExitStatus(err))
}

// TestNewService_StartsADevelopmentBuild shows that the service starts
// when the check passes, and that this test binary, whose version is a
// development version, passes the real check with or without the tag.
func TestNewService_StartsADevelopmentBuild(t *testing.T) {
	t.Parallel()

	svc, err := newService(nil, func() error { return sigchain.CheckRelease(true, "(devel)") })
	require.NoError(t, err)
	require.NotNil(t, svc)

	svc, err = NewService(nil)
	require.NoError(t, err)

	if sigchain.TestRoots() {
		assert.Len(t, svc.Roots.Roots, 1, "the tagged build trusts the one test root")
	}
}
