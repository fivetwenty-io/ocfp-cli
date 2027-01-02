package aws

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// refusingEC2 refuses every change of an instance's attributes with err.
type refusingEC2 struct {
	EC2API

	err error
}

func (f refusingEC2) ModifyInstanceAttribute(context.Context, *ec2.ModifyInstanceAttributeInput,
	...func(*ec2.Options),
) (*ec2.ModifyInstanceAttributeOutput, error) {
	return nil, f.err
}

// Teardown clears a guest's protection before it deletes it, and drops the
// record of a guest that is gone. Only EC2's own not-found may say so. The
// call still fails, which is what bootstrap warns about.
func TestEnsureGuestOptionsTypesOnlyANotFound(t *testing.T) {
	answered := func(status int, code string) error {
		return &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "message"},
		}
	}

	for name, tc := range map[string]struct {
		err  error
		gone bool
	}{
		"an instance that is gone": {err: answered(http.StatusBadRequest, "InvalidInstanceID.NotFound"), gone: true},
		"access denied":            {err: answered(http.StatusForbidden, "UnauthorizedOperation")},
		"throttling":               {err: answered(http.StatusServiceUnavailable, "RequestLimitExceeded")},
		"a malformed instance ID":  {err: answered(http.StatusBadRequest, "InvalidInstanceID.Malformed")},
		"a timeout":                {err: context.DeadlineExceeded},
		"a server error":           {err: answered(http.StatusInternalServerError, "InternalError")},
		"404 in the text":          {err: errors.New("proxy: 404 page not found")},
	} {
		manager := &ComputeManager{ec2: refusingEC2{err: tc.err}}

		err := manager.EnsureGuestOptions(context.Background(), "i-0123456789abcdef0", cpi.GuestOptions{})
		if err == nil {
			t.Errorf("%s: the call succeeded", name)
		} else if got := cpi.IsNotFound(err); got != tc.gone {
			t.Errorf("%s: not found %v, want %v (%v)", name, got, tc.gone, err)
		}
	}
}
