package pulse

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// FetchStateKeys reads the state signing keys from pulsed's admin API (GET /api/admin/v1/states/keys). baseURL is
// the dashboard URL (https://events.example.com), token an admin API token with states.read. A nil client uses
// one with a 10 second timeout. Use it with StateKeysFunc, or pass the result to StateKeys.
func FetchStateKeys(ctx context.Context, client *http.Client, baseURL, token string) ([]StateKey, error) {
	if client == nil {
		client = &http.Client{Timeout: stateKeyTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/admin/v1/states/keys", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pulse: state keys: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Keys []struct {
			PublicKey string `json:"public_key"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("pulse: state keys: %w", err)
	}
	keys := make([]StateKey, 0, len(out.Keys))
	for _, k := range out.Keys {
		pk, err := ParseStateKey(k.PublicKey)
		if err != nil {
			return nil, err
		}
		keys = append(keys, pk)
	}
	return keys, nil
}
