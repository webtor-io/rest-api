package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A request that fails because its client left is the client's doing: 499
// and an info line. A cancellation while the client is still there, or any
// other error of a client that left, keeps its status.
func TestErrorHandler_clientGone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	grpcCanceled := status.Error(codes.Canceled, "context canceled")
	for name, tc := range map[string]struct {
		err  error
		gone bool
		want int
	}{
		"store call canceled, client gone":  {errors.Wrap(grpcCanceled, "failed to get manifest"), true, statusClientClosedRequest},
		"magnet wait canceled, client gone": {errors.Wrap(grpcCanceled, "magnet timeout"), true, statusClientClosedRequest},
		"context canceled, client gone":     {errors.Wrap(context.Canceled, "failed to read"), true, statusClientClosedRequest},
		"store call canceled, client there": {errors.Wrap(grpcCanceled, "failed to get manifest"), false, http.StatusInternalServerError},
		"not found, client gone":            {errors.New("not found infoHash=x"), true, http.StatusNotFound},
		"magnet deadline, client there":     {errors.Wrap(status.Error(codes.DeadlineExceeded, "deadline"), "magnet timeout"), false, http.StatusRequestTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			hook := test.NewGlobal()
			defer hook.Reset()
			r := newRouter()
			r.Use((&Web{}).errorHandler)
			r.GET("/resource/:resource_id", func(c *gin.Context) { _ = c.Error(tc.err) })
			total := httpRequestsTotal.WithLabelValues("/resource/:resource_id", "GET", strconv.Itoa(tc.want))
			before := counter(t, total)

			req := httptest.NewRequest(http.MethodGet, "/resource/08ada5a7a6183aae1e09d831df6748d566095a10", nil)
			if tc.gone {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			assert.Equal(t, tc.want, rec.Code)
			assert.Equal(t, 1.0, counter(t, total)-before, "requests_total delta for %d", tc.want)
			if tc.want == statusClientClosedRequest {
				for _, e := range hook.AllEntries() {
					assert.GreaterOrEqual(t, e.Level, logrus.InfoLevel, "a client that left is not a warning or an error: %s", e.Message)
				}
				assert.Equal(t, "client closed request", hook.LastEntry().Message)
			}
		})
	}
}
