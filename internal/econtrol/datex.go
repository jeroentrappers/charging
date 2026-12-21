package econtrol

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/appmire/charging/internal/datex"
)

// The register's DATEX II status publication carries the live status of every
// refill point in one document (~92 MB, ~2 s; generated on request, no delta
// parameters). It has no prices and its identities differ from the REST API's,
// so it only overlays status onto points read through search or the walk.
const datexStatusPath = "/datex2/v3.5/energy-infrastructure-status-publication"

// datexTimeout covers downloading the publication; the client's 30 s per-request
// timeout is sized for the small REST answers.
const datexTimeout = 3 * time.Minute

// DatexStatuses returns the live status per EVSE id from the DATEX II status
// publication.
func (c *Client) DatexStatuses(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, datexTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+datexStatusPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Apikey", c.APIKey)
	req.Header.Set("Referer", c.Referer)
	req.Header.Set("Accept", "application/xml")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("datex status: http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<30))
	if err != nil {
		return nil, fmt.Errorf("datex status: %w", err)
	}
	pub, err := datex.ParseAFIRStatus(body)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(pub))
	for id, st := range pub {
		if evse := evseFromRefillPoint(id); evse != "" && st.Status != "" {
			out[evse] = st.Status
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("datex status: no refill point statuses")
	}
	return out, nil
}

// evseFromRefillPoint recovers the EVSE id from a DATEX refill point id, which
// is "<site id>-<EVSE id>-rp" with a three-part site id ("AT-002-EJJZ5U89RX0G").
// EVSE ids may themselves contain dashes, so only the first three are split off.
func evseFromRefillPoint(id string) string {
	id = strings.TrimSuffix(id, "-rp")
	parts := strings.SplitN(id, "-", 4)
	if len(parts) != 4 {
		return ""
	}
	return parts[3]
}
