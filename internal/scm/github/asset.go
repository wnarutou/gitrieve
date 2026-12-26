package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v56/github"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/githubapi"
	"github.com/wnarutou/gitrieve/internal/retry"
	"github.com/wnarutou/gitrieve/internal/ui"
)

func (c *Client) DownloadAsset(ctx context.Context, owner, repo string, id int64) (io.ReadCloser, error) {
	var resp *assetResponse
	err := retry.Do(ctx, config.GetRetryConfigContext(ctx), func() error {
		var err error
		resp, err = c.openAsset(ctx, owner, repo, id, 0, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// DownloadAssetTo downloads into a caller-owned staging file. Progress is
// retained across retries of this call only. Two consecutive retries without
// extending the download stop the transfer. The caller must not publish the
// file on error and must rewind it before reading on success.
func (c *Client) DownloadAssetTo(ctx context.Context, owner, repo string, id, size int64, dst *os.File) error {
	if size < 0 {
		return errors.New("invalid release asset size")
	}
	var offset int64
	var etag string
	var furthestOffset int64
	started := false
	transfer := func() error {
		if etag == "" || offset == size {
			// Without a strong validator we cannot splice two responses.
			offset, etag = 0, ""
		}
		if started {
			ui.Printf("Retrying release asset %d from byte %d/%d", id, offset, size)
		}
		started = true

		requestedOffset := offset
		resp, err := c.openAsset(ctx, owner, repo, id, offset, etag)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		defer resp.Body.Close()
		bodyStarted := time.Now()
		bodyPhase := "api-body"
		if resp.cdn {
			bodyPhase = "cdn-body"
		}
		var written, bodyOffset int64
		category := "invalid-response"
		defer func() {
			// A full fallback can re-download bytes below the high-water mark.
			newBytes := max(0, bodyOffset+written-furthestOffset)
			ui.Printf("Release asset %d: phase=%s range_start=%d status=%d bytes_written=%d new_bytes=%d elapsed=%s category=%s",
				id, bodyPhase, requestedOffset, resp.StatusCode, written, newBytes,
				time.Since(bodyStarted).Round(time.Millisecond), category)
		}()
		if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
			return errors.New("unexpected content encoding for release asset")
		}

		switch resp.StatusCode {
		case http.StatusOK:
			// Range was ignored or If-Range did not match. Replace the whole
			// staging file instead of appending the new representation.
			offset, etag = 0, strongAssetETag(resp.Response)
			if err := dst.Truncate(0); err != nil {
				category = "local-io"
				return fmt.Errorf("truncate release asset staging file: %w", err)
			}
		case http.StatusPartialContent:
			want := fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size)
			if offset == 0 || resp.Header.Get("Content-Range") != want {
				return errors.New("invalid Content-Range for release asset")
			}
			if strongAssetETag(resp.Response) != etag {
				return errors.New("release asset ETag changed during resume")
			}
		case http.StatusRequestedRangeNotSatisfiable:
			category = "range-rejected"
			offset, etag = 0, ""
			return assetTransferError("resume", errors.New("server rejected release asset range (HTTP 416)"))
		default:
			return fmt.Errorf("unexpected HTTP %d for release asset", resp.StatusCode)
		}

		remaining := size - offset
		if resp.ContentLength >= 0 && resp.ContentLength != remaining {
			return fmt.Errorf("release asset Content-Length is %d, expected %d", resp.ContentLength, remaining)
		}
		if _, err := dst.Seek(offset, io.SeekStart); err != nil {
			category = "local-io"
			return fmt.Errorf("seek release asset staging file: %w", err)
		}
		bodyOffset = offset
		writer := &assetFileWriter{file: dst}
		n, readErr := io.Copy(writer, io.LimitReader(resp.Body, remaining))
		written = n
		if writer.err != nil {
			category = "local-io"
			return fmt.Errorf("write release asset staging file: %w", writer.err)
		}
		if n < remaining {
			offset += n
			if readErr == nil {
				readErr = io.ErrUnexpectedEOF
			}
		} else if readErr == nil {
			// Read to EOF even for chunked bodies. Never allow extra bytes,
			// and do not accept missing HTTP framing after the last byte.
			switch _, err := io.CopyN(io.Discard, resp.Body, 1); {
			case err == nil:
				return errors.New("release asset body exceeds expected size")
			case err == io.EOF:
				err := ctx.Err()
				category = assetFailureCategory(err)
				return err
			default:
				readErr = err
			}
		}
		if ctx.Err() != nil {
			category = assetFailureCategory(ctx.Err())
			return ctx.Err()
		}
		category = assetFailureCategory(readErr)
		if errors.Is(readErr, io.ErrUnexpectedEOF) {
			return assetTransferError("read", io.ErrUnexpectedEOF)
		}
		return assetTransferError("read", errors.New("release asset body read failed ("+category+")"))
	}

	cfg := config.GetRetryConfigContext(ctx)
	cfg.MaxRetries = 2
	return retry.DoWithProgress(ctx, cfg, func() (bool, error) {
		err := transfer()
		// If Range is ignored or unavailable, re-downloading the same
		// prefix must not reset the retry budget.
		progressed := offset > furthestOffset
		furthestOffset = max(furthestOffset, offset)
		return progressed, err
	})
}

// Keep local write failures separate from network/body errors returned by Copy.
type assetFileWriter struct {
	file *os.File
	err  error
}

func (w *assetFileWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	w.err = err
	return n, err
}

func strongAssetETag(resp *http.Response) string {
	tag := resp.Header.Get("ETag")
	if len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' {
		return tag
	}
	return ""
}

// Mark a body/transport error as retryable using the existing request policy.
// The display URL is intentionally static: signed asset URLs are credentials.
func assetTransferError(op string, err error) error {
	return &url.Error{Op: op, URL: "GitHub release asset", Err: err}
}

func assetRequestHeaders(req *http.Request, accept string, offset int64, etag string) {
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		req.Header.Set("If-Range", etag)
	}
}

func assetRangeResponse(status int, offset int64) bool {
	return status == http.StatusRequestedRangeNotSatisfiable && offset > 0
}

func assetRedirect(status int) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	default:
		return false
	}
}

var (
	errAssetAPIRedirectLimit = errors.New("too many release asset API redirects")
	errAssetCDNRedirectLimit = errors.New("too many release asset CDN redirects")
	errInvalidAssetRedirect  = errors.New("invalid release asset redirect")
)

type assetResponse struct {
	*http.Response
	cdn bool
}

// Repository moves and renames can redirect to a named or numeric repository
// endpoint for the same asset. Only those routes may reuse the API transport,
// which adds the bearer token on every round trip.
func isAssetAPIURL(base, target *url.URL, id int64) bool {
	if !strings.EqualFold(base.Scheme, target.Scheme) ||
		!strings.EqualFold(base.Host, target.Host) ||
		target.User != nil || target.RawQuery != "" {
		return false
	}
	route, ok := strings.CutPrefix(target.EscapedPath(), base.EscapedPath())
	if !ok {
		return false
	}
	repo, ok := strings.CutSuffix(route, "/releases/assets/"+strconv.FormatInt(id, 10))
	if !ok {
		return false
	}
	parts := strings.Split(repo, "/")
	switch {
	case len(parts) == 2 && parts[0] == "repositories":
		_, err := strconv.ParseUint(parts[1], 10, 64)
		return err == nil
	case len(parts) == 3 && parts[0] == "repos":
		return parts[1] != "" && parts[2] != ""
	default:
		return false
	}
}

func (c *Client) openAsset(ctx context.Context, owner, repo string, id, offset int64, etag string) (*assetResponse, error) {
	var resp *http.Response
	var redirect *url.URL
	var apiStatus int
	apiStarted := time.Now() // Includes waiting for an API/credential permit.
	err := githubapi.Do(ctx, "core", c.accounts, func(token string) (githubapi.Observation, error) {
		apiStatus = 0
		client := githubapi.NewREST(c.c, token)
		req, err := client.NewRequest(http.MethodGet, fmt.Sprintf("repos/%s/%s/releases/assets/%d", owner, repo, id), nil)
		if err != nil {
			return githubapi.Observation{}, err
		}
		assetRequestHeaders(req, "application/octet-stream", offset, etag)
		hc := client.Client()
		hc.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if !isAssetAPIURL(client.BaseURL, next.URL, id) {
				return http.ErrUseLastResponse
			}
			if len(via) >= 10 { // Match the standard HTTP client's redirect limit.
				return errAssetAPIRedirectLimit
			}
			return nil
		}
		response, err := hc.Do(req.WithContext(ctx))
		if err != nil {
			if errors.Is(err, errAssetAPIRedirectLimit) {
				return githubapi.Observation{}, errAssetAPIRedirectLimit
			}
			return githubapi.ObserveError(err), err
		}
		apiStatus = response.StatusCode
		if assetRedirect(response.StatusCode) {
			defer response.Body.Close()
			redirect, err = response.Location()
			if err != nil {
				return githubapi.Observation{}, errInvalidAssetRedirect
			}
			return githubapi.Observation{}, nil
		}
		if !assetRangeResponse(response.StatusCode, offset) {
			if err := github.CheckResponse(response); err != nil {
				response.Body.Close()
				return githubapi.ObserveError(err), err
			}
		}
		resp = response
		return githubapi.Observation{}, nil
	})
	apiCategory := assetFailureCategory(err)
	switch {
	case err == nil && redirect != nil:
		apiCategory = "redirect"
	case err != nil && apiStatus >= 400:
		apiCategory = "http-error"
	}
	logAssetRequest(id, "api-request", offset, apiStatus, apiStarted, apiCategory)
	if err != nil {
		return nil, err
	}
	if redirect == nil {
		return &assetResponse{Response: resp}, nil
	}

	// Authorization is complete. A fresh request sends no GitHub credentials
	// and does not occupy an account/global API permit during CDN transfer.
	cdnStarted := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, redirect.String(), nil)
	if err != nil {
		logAssetRequest(id, "cdn-request", offset, 0, cdnStarted, "invalid-url")
		return nil, errors.New("invalid release asset download URL")
	}
	assetRequestHeaders(request, "*/*", offset, etag)
	hc := *http.DefaultClient
	if hc.CheckRedirect == nil {
		hc.CheckRedirect = func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 10 { // Same limit as the standard client's default policy.
				return errAssetCDNRedirectLimit
			}
			return nil
		}
	}
	resp, err = hc.Do(request)
	if err != nil {
		logAssetRequest(id, "cdn-request", offset, 0, cdnStarted, assetFailureCategory(err))
		// Do not return or wrap the raw error: it can contain a signed URL
		// (including a nested redirect URL).
		return nil, assetTransferError("request", errors.New("CDN connection or redirect failed"))
	}
	if (resp.StatusCode >= 200 && resp.StatusCode < 300) || assetRangeResponse(resp.StatusCode, offset) {
		logAssetRequest(id, "cdn-request", offset, resp.StatusCode, cdnStarted, "ok")
		return &assetResponse{Response: resp, cdn: true}, nil
	}
	logAssetRequest(id, "cdn-request", offset, resp.StatusCode, cdnStarted, "http-error")
	resp.Body.Close()
	// Retain the status and Retry-After for the retry policy, but discard the
	// signed URL and any response body before formatting an error.
	return nil, &github.ErrorResponse{Response: &http.Response{
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Request:    &http.Request{Method: http.MethodGet, URL: &url.URL{Host: redirect.Hostname()}},
	}, Message: "release asset CDN request failed"}
}
