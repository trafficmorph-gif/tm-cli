package cli

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/spf13/cobra"
)

// `tm runs start --wait` asks the server for the run's state for as long as
// the run lasts, so one lost connection, a proxy's 502 during a deploy or a
// 429 because several pipelines share an account mustn't fail a build whose
// run is still going. Those are retried here. Only the requests that read
// state are: starting the run is never repeated, since a request that seems
// to have failed may have started it.

// maxPollOutage is how long the server may go without one usable answer
// before the wait gives up. It's shorter than --wait-timeout's default so
// that a server that is gone doesn't hold a CI job until then. A variable
// only for the tests.
var maxPollOutage = 5 * time.Minute

// maxRetryDelay caps the backoff between retries, not a server's Retry-After.
const maxRetryDelay = 30 * time.Second

// transientError is a failure that repeating the request may get past: no
// answer at all, a 429 or a 5xx.
type transientError struct {
	err        error
	retryAfter time.Duration // from the response's Retry-After; 0 without one
}

func (e *transientError) Error() string { return e.err.Error() }
func (e *transientError) Unwrap() error { return e.err }

// responseError is errorFromResponse for a polling request: nil below 400, a
// transientError for 429 and 5xx, a plain error for every other 4xx.
func responseError(resp *http.Response, body []byte) error {
	if resp.StatusCode < 400 {
		return nil
	}
	err := errorFromResponse(resp.StatusCode, body)
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return &transientError{err: err, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	return err
}

// parseRetryAfter reads a Retry-After header, which is a number of seconds
// (what TrafficMorph sends) or an HTTP date (what a proxy may send). Returns
// 0 for one that is missing, unreadable or already past.
func parseRetryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 63); err == nil {
		return time.Duration(min(seconds, 24*60*60)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}

// pollRetry paces the retries of one polling loop. Start with only the
// deadline set, and go back to that after an answer so that the next outage
// is counted afresh.
type pollRetry struct {
	deadline time.Time // give up by then even if maxPollOutage allows more
	since    time.Time // the first failure
	failures int
	delay    time.Duration
}

// wait reports the failure on stderr and sleeps until the request should be
// repeated. It returns an error instead when that would be too late.
func (r *pollRetry) wait(cmd *cobra.Command, what string, failure *transientError) error {
	now := time.Now()
	if r.failures == 0 {
		r.since = now
		r.delay = runsStart.pollInterval
		if r.delay <= 0 {
			r.delay = time.Second
		}
	}
	r.failures++

	delay := min(r.delay, maxRetryDelay)
	r.delay = 2 * delay
	if failure.retryAfter > 0 {
		// Every client of a rate-limited account is told about the same
		// moment, so spread them out instead of having them collide again.
		delay = failure.retryAfter + rand.N(delay)
	}

	giveUp := r.since.Add(maxPollOutage)
	if r.deadline.Before(giveUp) {
		giveUp = r.deadline
	}
	if now.Add(delay).After(giveUp) {
		return fmt.Errorf("%w; gave up after %d failed attempt(s)", failure, r.failures)
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "Could not %s: %v. Retrying in %s...\n",
		what, failure, delay.Round(100*time.Millisecond))
	select {
	case <-time.After(delay):
		return nil
	case <-cmd.Context().Done():
		return cmd.Context().Err()
	}
}
