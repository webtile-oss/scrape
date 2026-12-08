package client

import (
	"encoding/json"
	"fmt"

	"github.com/webtile-oss/scrape/internal/httpapi"
	"github.com/webtile-oss/scrape/internal/rcerr"
)

// knownCodes lists every rcerr code. A code outside this set in a daemon answer is treated as INTERNAL_ERROR.
var knownCodes = map[rcerr.Code]bool{
	rcerr.CodeInvalidURL:         true,
	rcerr.CodeUnsupportedFormat:  true,
	rcerr.CodeUnauthorized:       true,
	rcerr.CodeSSRFBlocked:        true,
	rcerr.CodeBodyTooLarge:       true,
	rcerr.CodeQueueTimeout:       true,
	rcerr.CodeMemoryPressure:     true,
	rcerr.CodeChallengeBlocked:   true,
	rcerr.CodeRateLimited:        true,
	rcerr.CodeBrowserUnavailable: true,
	rcerr.CodeEgressUnavailable:  true,
	rcerr.CodeUpstreamTimeout:    true,
	rcerr.CodeFetchFailed:        true,
	rcerr.CodeInvalidRequest:     true,
	rcerr.CodeExtractFailed:      true,
	rcerr.CodeInternal:           true,
}

// statusError returns the error of a failed answer with HTTP status and body. An ErrorResponse with a known code keeps
// its code and message. Anything else becomes INTERNAL_ERROR, which names the status but never the body.
func statusError(status int, body []byte) error {
	var answer httpapi.ErrorResponse
	if err := json.Unmarshal(body, &answer); err != nil || !knownCodes[rcerr.Code(answer.Code)] {
		return rcerr.New(rcerr.CodeInternal, fmt.Sprintf("daemon answered HTTP %d", status))
	}
	return rcerr.New(rcerr.Code(answer.Code), answer.Error)
}
