package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const (
	discordAPI = "https://discord.com/api/v10"
	userAgent  = "DiscordBot (https://github.com/asadullahbro/ASDL-Hub, 1.0)"
)

type application struct {
	ID                      string `json:"id"`
	Name                    string `json:"name"`
	VerifyKey               string `json:"verify_key"`
	InteractionsEndpointURL string `json:"interactions_endpoint_url"`
}

// request calls Discord's API. token is empty for interaction replies, whose URL is the credential.
func (b *Bot) request(ctx context.Context, token, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.api+path, rd)
	if err != nil {
		return errors.New("could not build the request to Discord")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if token != "" {
		req.Header.Set("Authorization", "Bot "+token)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		// The error text contains the URL, which is a secret for interaction replies.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("could not reach Discord: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("Discord refused the bot token")
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("Discord answered %d: %s", resp.StatusCode, cut(string(raw), 300))
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}
