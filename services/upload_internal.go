package services

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"

	"github.com/webtor-io/rest-api/services/uploads"
)

// The /internal/uploads routes are web-ui's way to users' own files: it keeps
// the quota, rest-api issues upload IDs and write tokens. They are not part of
// the public API: RapidAPI's gateway answers 404 on /internal.

const (
	uploadTokenMaxTTL  = 16 * time.Minute // exp ≤ now + this
	uploadTokenMaxBody = 64 << 10         // bytes of POST /internal/uploads/token
)

type uploadViewer struct {
	UID           string `json:"uid"`
	SessionID     string `json:"sessionID"`
	Domain        string `json:"domain"`
	Role          string `json:"role"`
	Rate          string `json:"rate"`
	Agent         string `json:"agent"`
	RemoteAddress string `json:"remoteAddress"`
}

type uploadTokenRequest struct {
	ID     string       `json:"id"`
	Up     string       `json:"up"`
	Lim    int64        `json:"lim"`
	Exp    int64        `json:"exp"`
	Viewer uploadViewer `json:"viewer"`
}

type uploadTokenResponse struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

// uploadWriteClaims is web-ui's Grant on the wire: same keys, same omitempty.
type uploadWriteClaims struct {
	jwt.RegisteredClaims        // only ExpiresAt
	Rate                 string `json:"rate,omitempty"`
	Role                 string `json:"role,omitempty"`
	SessionID            string `json:"sessionID"`
	Domain               string `json:"domain"`
	Agent                string `json:"agent"`
	RemoteAddress        string `json:"remoteAddress"`
	Hash                 string `json:"hash"`
	Uid                  string `json:"uid"`
	Up                   string `json:"up"`
	Lim                  int64  `json:"lim"`
}

var (
	// errUploadTokenBody answers every decoder error: a bare one would be a
	// 500 carrying the key and the value in its text.
	errUploadTokenBody = &apiError{Status: http.StatusBadRequest, Msg: "upload token: body"}
	errUploadBadID     = &apiError{Status: http.StatusBadRequest, Msg: "upload: bad id"}
	errUploadsNoTarget = &apiError{Status: http.StatusServiceUnavailable, Msg: "uploads are off: no proxy target"}
)

// seederStatus is a 502 by type for THP's or the seeder's answer other than
// 204 and 410: through errorStatus a 404 would be rest-api's own, which
// web-ui reads as "no such route".
func seederStatus(code int) *apiError {
	return &apiError{Status: http.StatusBadGateway, Msg: fmt.Sprintf("seeder status %d", code)}
}

// uploadCaller lets web-ui's X-Token through: internal, and none of the keys
// hash, up, lim, whatever their value. Every upload service token (the
// manifest's, the seal's, the delete's) carries hash and travels in a query
// to THP; web-ui's InternalClaims carries none of them.
func (s *Web) uploadCaller(g *gin.Context) error {
	c := readClaims(g, s.secret)
	if !c.Internal {
		return errInternalOnly
	}
	for _, k := range []string{"hash", "up", "lim"} {
		if _, ok := c.raw[k]; ok {
			return errInternalOnly
		}
	}
	return nil
}

func badUploadToken(field string) error {
	return &apiError{Status: http.StatusBadRequest, Msg: "upload token: " + field}
}

// check names the first field that fails, never its value.
func (r *uploadTokenRequest) check(now time.Time) error {
	switch {
	case r.Up != "new" && r.Up != "add":
		return badUploadToken("up")
	case r.Up == "new" && r.ID != "", r.Up == "add" && !uploads.Owned(r.ID):
		return badUploadToken("id")
	case r.Lim <= 0:
		return badUploadToken("lim")
	case r.Exp <= now.Unix() || r.Exp > now.Add(uploadTokenMaxTTL).Unix():
		return badUploadToken("exp")
	case !uidRe.MatchString(r.Viewer.UID):
		return badUploadToken("viewer.uid")
	}
	return nil
}

// signUploadToken is the write token THP and the seeder take from web-ui.
func signUploadToken(secret, id string, r *uploadTokenRequest) (string, error) {
	v := r.Viewer
	c := uploadWriteClaims{
		RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Unix(r.Exp, 0))},
		Rate:             v.Rate,
		Role:             v.Role,
		SessionID:        v.SessionID,
		Domain:           v.Domain,
		Agent:            v.Agent,
		RemoteAddress:    v.RemoteAddress,
		Hash:             id,
		Uid:              v.UID,
		Up:               r.Up,
		Lim:              r.Lim,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, &c).SignedString([]byte(secret))
}

// postUploadToken issues a new upload ID (up new) or takes the caller's
// (up add) and signs its write token. The owner of an add is checked by
// web-ui. Nothing is logged here: refusals are errorHandler's, by Msg.
func (s *Web) postUploadToken(g *gin.Context) {
	if err := s.uploadCaller(g); err != nil {
		g.Error(err)
		return
	}
	var r uploadTokenRequest
	d := json.NewDecoder(http.MaxBytesReader(g.Writer, g.Request.Body, uploadTokenMaxBody))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		g.Error(errUploadTokenBody)
		return
	}
	if err := r.check(time.Now()); err != nil {
		g.Error(err)
		return
	}
	id := r.ID
	if r.Up == "new" {
		id = uploads.NewID()
	}
	tok, err := signUploadToken(s.secret, id, &r)
	if err != nil {
		g.Error(err)
		return
	}
	g.PureJSON(http.StatusOK, &uploadTokenResponse{ID: id, Token: tok})
}

func (s *Web) putUpload(g *gin.Context)    { s.uploadCall(g, http.MethodPut) }
func (s *Web) deleteUpload(g *gin.Context) { s.uploadCall(g, http.MethodDelete) }

// uploadCall seals (PUT) or deletes (DELETE) the upload :id on its seeder
// through THP. 204 and 410 pass through; any other answer is a 502.
func (s *Web) uploadCall(g *gin.Context, method string) {
	if err := s.uploadCaller(g); err != nil {
		g.Error(err)
		return
	}
	id := g.Param("id")
	if !uploads.Owned(id) {
		g.Error(errUploadBadID)
		return
	}
	if s.rm.uploads == nil {
		g.Error(errUploadsNoTarget)
		return
	}
	code, err := s.rm.uploads.Call(g.Request.Context(), method, id)
	switch {
	case err != nil:
		g.Error(err)
	case code == http.StatusNoContent || code == http.StatusGone:
		g.Status(code)
	default:
		g.Error(seederStatus(code))
	}
}
