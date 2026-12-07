package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/webtile-oss/scrape/internal/rcerr"
)

// maxBodyBytes caps the body of a POST request that carries JSON.
const maxBodyBytes = 1 << 20

// bodyReadTimeout bounds the reading of an accepted request body. readBody clears the deadline once the body is read, so
// the service call that follows is not cut short. It is a variable so that tests can shorten it.
var bodyReadTimeout = 30 * time.Second

// readJSON checks the media type of a POST request and decodes its one JSON object into v. It writes the error
// response and returns false when the request is refused, or when its body cannot be read (see readBody).
func (h *handler) readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if !isJSONMediaType(r.Header.Get("Content-Type")) {
		h.refuseUnread(w, r, http.StatusUnsupportedMediaType, string(rcerr.CodeInvalidRequest),
			"Content-Type must be application/json")
		return false
	}
	return h.readBody(w, r, func(body io.Reader) error { return decodeJSON(body, v) })
}

// readBody runs read on the body of r, which holds at most maxBodyBytes, under the body read deadline bodyReadTimeout.
// The deadline is cleared once read succeeds. A read that fails is answered with its error response: a body that timed
// out is refused with INVALID_REQUEST, and the error mapping of decodeError applies to the rest. The connection is closed
// after such an answer, because the body was not read to its end. readBody returns false when it answered the request.
func (h *handler) readBody(w http.ResponseWriter, r *http.Request, read func(body io.Reader) error) bool {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.fail(w, r, fmt.Errorf("set body read deadline: %w", err))
		return false
	}
	if err := read(http.MaxBytesReader(w, r.Body, maxBodyBytes)); err != nil {
		w.Header().Set("Connection", "close")
		var bodyErr *rcerr.Error
		if errors.Is(err, os.ErrDeadlineExceeded) && errors.As(err, &bodyErr) {
			// net/http cancels the request context when a body read fails, so fail would take the client for gone.
			h.writeError(w, r, StatusForCode(bodyErr.Code), string(bodyErr.Code), bodyErr.Message)
			return false
		}
		h.fail(w, r, err)
		return false
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.fail(w, r, fmt.Errorf("clear body read deadline: %w", err))
		return false
	}
	return true
}

// isJSONMediaType reports whether a Content-Type value is application/json. A charset parameter is allowed when it
// names UTF-8.
func isJSONMediaType(contentType string) bool {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return false
	}
	charset, hasCharset := params["charset"]
	return !hasCharset || strings.EqualFold(charset, "utf-8")
}

// decodeJSON decodes exactly one JSON value from body into v. Unknown object fields are rejected, and so is any data
// after the value. The errors are INVALID_REQUEST or BODY_TOO_LARGE and they name fields, never values.
func decodeJSON(body io.Reader, v any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return decodeError(err)
	}
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return rcerr.New(rcerr.CodeInvalidRequest, "request body must contain exactly one JSON value")
	default:
		return decodeError(err)
	}
}

// decodeError maps an error of json.Decoder to the error that the response reports.
func decodeError(err error) error {
	var tooLarge *http.MaxBytesError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &tooLarge):
		return rcerr.New(rcerr.CodeBodyTooLarge, "request body must not exceed 1 MiB")
	case errors.Is(err, os.ErrDeadlineExceeded):
		return rcerr.Wrap(rcerr.CodeInvalidRequest, "request body timed out", err)
	case errors.Is(err, io.EOF):
		return rcerr.New(rcerr.CodeInvalidRequest, "request body must contain a JSON object")
	case errors.As(err, &typeErr) && typeErr.Field != "":
		return rcerr.New(rcerr.CodeInvalidRequest, fmt.Sprintf("field %s has the wrong JSON type", typeErr.Field))
	case errors.As(err, &typeErr):
		return rcerr.New(rcerr.CodeInvalidRequest, "request body has the wrong JSON type")
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return rcerr.New(rcerr.CodeInvalidRequest, err.Error())
	default:
		return rcerr.New(rcerr.CodeInvalidRequest, "request body is not valid JSON")
	}
}
