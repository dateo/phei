package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// api sends messages from phei's business number through the WhatsApp
// Cloud API.
type api struct {
	http  *http.Client
	url   string // .../<version>/<phone number id>/messages
	token string
}

// apiError is an error the Graph API reported.
type apiError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
	Details string `json:"-"`
}

func (e *apiError) Error() string {
	s := fmt.Sprintf("whatsapp: %s (%d)", e.Message, e.Code)
	if e.Details != "" {
		s += ": " + e.Details
	}
	return s
}

// send posts one message and returns its id.
func (a *api) send(ctx context.Context, msg map[string]any) (string, error) {
	msg["messaging_product"] = "whatsapp"
	body, err := json.Marshal(msg)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		Error *struct {
			apiError
			ErrorData struct {
				Details string `json:"details"`
			} `json:"error_data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("whatsapp: %s: %s", resp.Status, bytes.TrimSpace(raw))
	}
	if r.Error != nil {
		e := r.Error.apiError
		e.Details = r.Error.ErrorData.Details
		return "", &e
	}
	if resp.StatusCode != http.StatusOK || len(r.Messages) == 0 {
		return "", fmt.Errorf("whatsapp: %s: %s", resp.Status, bytes.TrimSpace(raw))
	}
	return r.Messages[0].ID, nil
}

func text(to, body, replyTo string) map[string]any {
	m := map[string]any{"recipient_type": "individual", "to": to, "type": "text",
		"text": map[string]any{"body": clip(body, 4096), "preview_url": false}}
	if replyTo != "" {
		m["context"] = map[string]any{"message_id": replyTo}
	}
	return m
}

func reaction(to, msgID, emoji string) map[string]any {
	return map[string]any{"recipient_type": "individual", "to": to, "type": "reaction",
		"reaction": map[string]any{"message_id": msgID, "emoji": emoji}}
}

func template(to string, t *Template, param string) map[string]any {
	return map[string]any{"recipient_type": "individual", "to": to, "type": "template",
		"template": map[string]any{
			"name":     t.Name,
			"language": map[string]any{"code": t.Language},
			"components": []any{map[string]any{"type": "body", "parameters": []any{
				map[string]any{"type": "text", "text": param},
			}}},
		}}
}
