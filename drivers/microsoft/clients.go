package microsoft

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// newHTTP returns a client that authenticates as the bot's app with scope.
func newHTTP(c *Config, scope string, base *http.Client) *http.Client {
	cc := clientcredentials.Config{
		ClientID:     c.AppID,
		ClientSecret: c.AppSecret,
		TokenURL:     c.LoginURL + "/" + url.PathEscape(c.TenantID) + "/oauth2/v2.0/token",
		Scopes:       []string{scope},
	}
	// The token requests go through base too (timeouts, tests).
	return cc.Client(context.WithValue(context.Background(), oauth2.HTTPClient, base))
}

// send does an authenticated JSON request and decodes the response into out.
func send(ctx context.Context, c *http.Client, method, url string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("%s %s: %s: %s", method, url, resp.Status, bytes.TrimSpace(msg))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// account is a Bot Framework channel account.
type account struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	AADObjectID string `json:"aadObjectId,omitempty"`
}

// activity is the part of a Bot Framework activity phei uses.
type activity struct {
	Type         string          `json:"type"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	ChannelID    string          `json:"channelId,omitempty"`
	ServiceURL   string          `json:"serviceUrl,omitempty"`
	From         *account        `json:"from,omitempty"`
	Recipient    *account        `json:"recipient,omitempty"`
	Conversation *conversation   `json:"conversation,omitempty"`
	Text         string          `json:"text,omitempty"`
	TextFormat   string          `json:"textFormat,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	Value        json.RawMessage `json:"value,omitempty"`
	ChannelData  json.RawMessage `json:"channelData,omitempty"`
	Attachments  []attachment    `json:"attachments,omitempty"`
	ReplyToID    string          `json:"replyToId,omitempty"`
}

type conversation struct {
	ID               string `json:"id"`
	TenantID         string `json:"tenantId,omitempty"`
	ConversationType string `json:"conversationType,omitempty"`
}

type attachment struct {
	ContentType string `json:"contentType"`
	Content     any    `json:"content"`
}

const cardContentType = "application/vnd.microsoft.card.adaptive"

// connector is the Bot Connector REST API (Teams).
type connector struct {
	http  *http.Client
	appID string
	name  string
}

// createConversation opens (or finds) the 1:1 chat of the bot with the user
// whose Entra object id is user. Teams answers 403 when the app is not
// installed for that user.
func (c *connector) createConversation(ctx context.Context, serviceURL, tenantID, user string) (string, error) {
	body := map[string]any{
		"bot":         account{ID: "28:" + c.appID, Name: c.name},
		"members":     []account{{ID: user}},
		"channelData": map[string]any{"tenant": map[string]string{"id": tenantID}},
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := send(ctx, c.http, http.MethodPost, serviceURL+"v3/conversations", body, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *connector) sendActivity(ctx context.Context, serviceURL, conversationID string, a activity) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	u := serviceURL + "v3/conversations/" + url.PathEscape(conversationID) + "/activities"
	if err := send(ctx, c.http, http.MethodPost, u, a, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func (c *connector) updateActivity(ctx context.Context, serviceURL, conversationID, activityID string, a activity) error {
	a.ID = activityID
	u := serviceURL + "v3/conversations/" + url.PathEscape(conversationID) + "/activities/" + url.PathEscape(activityID)
	return send(ctx, c.http, http.MethodPut, u, a, nil)
}

// graph is the Microsoft Graph API (Outlook mail).
type graph struct {
	http *http.Client
	base string
}

func (g *graph) sendMail(ctx context.Context, sender, to, subject, html string) error {
	body := map[string]any{
		"message": map[string]any{
			"subject":      subject,
			"body":         map[string]string{"contentType": "HTML", "content": html},
			"toRecipients": []any{map[string]any{"emailAddress": map[string]string{"address": to}}},
		},
		"saveToSentItems": false,
	}
	return send(ctx, g.http, http.MethodPost, g.base+"/users/"+url.PathEscape(sender)+"/sendMail", body, nil)
}
