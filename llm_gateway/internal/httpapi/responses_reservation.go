package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/google/uuid"

	"llm_gateway/internal/auth"
	"llm_gateway/internal/config"
	"llm_gateway/internal/models"
)

type modelReservationClient struct {
	endpoint         string
	token            string
	client           *http.Client
	retryUnavailable bool
}

func newModelReservationClient(cfg config.ResponsesConfig) (*modelReservationClient, error) {
	if cfg.ReservationOrigin == "" && cfg.ReservationTokenFile == "" && !cfg.RetryUnavailable {
		return nil, nil
	}
	invalid := errors.New("invalid Responses reservation origin or credential configuration")
	origin, err := url.Parse(cfg.ReservationOrigin)
	if err != nil || !cfg.Enabled || cfg.ReservationTimeout <= 0 ||
		origin.Hostname() == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" ||
		origin.ForceQuery || strings.Contains(cfg.ReservationOrigin, "#") ||
		(origin.Scheme != "https" && !(origin.Scheme == "http" && net.ParseIP(origin.Hostname()).IsLoopback())) {
		return nil, invalid
	}
	file, err := os.Open(cfg.ReservationTokenFile)
	if err != nil {
		return nil, invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, invalid
	}
	raw, err := io.ReadAll(io.LimitReader(file, 8193))
	token := strings.TrimSpace(string(raw))
	clear(raw)
	if err != nil || len(raw) > 8192 || len(token) < 16 || strings.IndexFunc(token, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return nil, invalid
	}
	return &modelReservationClient{
		endpoint: origin.String() + "/v1/breakers/model-reservations", token: token,
		retryUnavailable: cfg.RetryUnavailable,
		client: &http.Client{Timeout: cfg.ReservationTimeout, Transport: &http.Transport{ForceAttemptHTTP2: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func governedModelKey(key *auth.APIKeyRecord) bool {
	if key.ResponsesBudget == nil || !key.ResponsesBudget.DisableTools {
		return false
	}
	execution := key.Tags["execution_id"]
	tenant := key.Tags["tenant_id"]
	return key.Name == "thinkpixelar-"+execution && canonicalUUID(execution) && canonicalUUID(tenant)
}

func canonicalUUID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && s == id.String()
}

func (g *modelReservationClient) admit(ctx context.Context, key *auth.APIKeyRecord, step uuid.UUID, nano models.NanoUSD, tokens int64) bool {
	body, err := json.Marshal(struct {
		Version   string `json:"schema_version"`
		Tenant    string `json:"tenant_id"`
		Execution string `json:"ar_execution_id"`
		Step      string `json:"step_id"`
		Cost      int64  `json:"cost_micros"`
		Tokens    int64  `json:"tokens"`
	}{"1.0.0", key.Tags["tenant_id"], key.Tags["execution_id"], step.String(), int64(nano/1000 + (nano%1000+999)/1000), tokens})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := g.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusNoContent && ctx.Err() == nil
}
