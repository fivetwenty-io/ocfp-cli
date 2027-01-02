package aws

import (
	"errors"
	"net/http"
	"testing"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// Teardown trusts only a typed not-found. S3 says it with a 404, and load
// balancing with its own code and a 400.
func TestWrapAWSErrorTypesTheAPIsOwnNotFound(t *testing.T) {
	answered := func(status int, code string) error {
		return &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "message"},
		}
	}

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"a bucket that is gone":        {err: answered(http.StatusNotFound, "NoSuchBucket"), want: true},
		"a load balancer that is gone": {err: answered(http.StatusBadRequest, "LoadBalancerNotFound"), want: true},
		"a target group that is gone":  {err: answered(http.StatusBadRequest, "TargetGroupNotFound"), want: true},
		"a VPC that is gone":           {err: answered(http.StatusBadRequest, "InvalidVpcID.NotFound"), want: true},
		"a server error":               {err: answered(http.StatusInternalServerError, "InternalError")},
		"404 in the text":              {err: errors.New("proxy: 404 page not found")},
	} {
		if got := cpi.IsNotFound(WrapAWSError(tc.err, "delete")); got != tc.want {
			t.Errorf("%s: not found %v, want %v", name, got, tc.want)
		}
	}
}
