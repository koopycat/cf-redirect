package cloudflare

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/koopycat/cf-redirect/internal/domain"
)

// ItemsPage is one live list page. NextCursor is opaque; an empty cursor marks
// completion, regardless of how many items the page contains.
type ItemsPage struct {
	Items      []domain.Redirect
	NextCursor string
}

// CursorHistory guards a single traversal against immediate repeats and cursor
// cycles. Its zero value is ready to use. Check before publishing page items.
// A history belongs to one traversal and must not be shared concurrently.
type CursorHistory struct {
	seen map[string]struct{}
}

func (h *CursorHistory) Check(current, next string) error {
	if next == "" {
		return nil
	}
	if next == current {
		return fmt.Errorf("Cloudflare repeated pagination cursor %q", next)
	}
	if _, exists := h.seen[next]; exists {
		return fmt.Errorf("Cloudflare reused pagination cursor %q", next)
	}
	if h.seen == nil {
		h.seen = make(map[string]struct{})
	}
	h.seen[next] = struct{}{}
	return nil
}

// ListItemsPage reads one explicitly scoped page. Traversal callers must use a
// CursorHistory to validate NextCursor before publishing or appending Items.
func (c *Client) ListItemsPage(ctx context.Context, accountID, listID, cursor string) (ItemsPage, error) {
	query := url.Values{"per_page": {"500"}} // Cloudflare's maximum page size.
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	path := c.listPath(accountID, listID) + "?" + query.Encode()
	response, err := doJSON[[]RedirectItem](ctx, c, http.MethodGet, path, nil)
	if err != nil {
		return ItemsPage{}, fmt.Errorf("list redirect items page: %w", err)
	}
	// encoding/json leaves a slice nil for both absent and null results, but
	// allocates a non-nil slice for a valid empty array. Do not treat malformed
	// success envelopes as successful authentication or an empty live list.
	if response.Result == nil {
		return ItemsPage{}, fmt.Errorf("list redirect items page: Cloudflare response result must be an array, not missing or null")
	}
	items := make([]domain.Redirect, len(response.Result))
	for i, item := range response.Result {
		items[i] = item.domain()
	}
	return ItemsPage{Items: items, NextCursor: response.ResultInfo.Cursors.After}, nil
}

// VerifyListAccess checks read access to the configured list without traversing
// later pages. A valid empty list is sufficient; a missing/null result is not.
func (c *Client) VerifyListAccess(ctx context.Context, accountID, listID string) error {
	_, err := c.ListItemsPage(ctx, accountID, listID, "")
	return err
}
