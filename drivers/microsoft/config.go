// Package microsoft is the phei driver for Microsoft Teams and Outlook. One
// Azure Bot serves both channels: Teams gets Adaptive Cards in the user's
// chat with the bot, updated in place; Outlook gets Actionable Messages
// (mail with an Adaptive Card) sent through Microsoft Graph. Card buttons
// are Universal Actions (Action.Execute), so clicks from either client
// arrive at the bot's messaging endpoint, phei's /inbound/teams/messages.
package microsoft

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// Config is the drivers.microsoft section of phei's config.
type Config struct {
	// TenantID is the Entra tenant of the bot's app registration
	// (single-tenant bot).
	TenantID string `json:"tenant_id"`
	// AppID is the app (client) id of the bot's app registration.
	AppID string `json:"app_id"`
	// AppSecret is its client secret; AppSecretEnv names an environment
	// variable to read it from instead, which keeps it out of the file.
	AppSecret    string `json:"app_secret"`
	AppSecretEnv string `json:"app_secret_env"`
	// ServiceURL is the Bot Connector endpoint for proactive messages,
	// until a user's first activity tells the real one.
	ServiceURL string `json:"service_url"`
	// BotName is shown as the sender.
	BotName string `json:"bot_name"`

	Outlook OutlookConfig `json:"outlook"`

	// Endpoints, overridable for other clouds and tests.
	LoginURL       string `json:"login_url"`
	GraphURL       string `json:"graph_url"`
	OpenIDURL      string `json:"openid_url"`
	TokenIssuer    string `json:"token_issuer"`
	ConnectorScope string `json:"connector_scope"`
}

// OutlookConfig enables the outlook channel.
type OutlookConfig struct {
	// Sender is the mailbox mail is sent from (needs Graph Mail.Send for
	// the app, best limited to this mailbox by an application access
	// policy).
	Sender string `json:"sender"`
	// OriginatorID is the provider id from the Actionable Email Developer
	// Dashboard; without it Outlook shows the plain mail only.
	OriginatorID string `json:"originator_id"`
}

func (c *Config) parse(raw json.RawMessage) error {
	if err := json.Unmarshal(raw, c); err != nil {
		return err
	}
	if c.AppSecretEnv != "" {
		c.AppSecret = os.Getenv(c.AppSecretEnv)
	}
	switch {
	case c.TenantID == "":
		return fmt.Errorf("tenant_id is required")
	case c.AppID == "":
		return fmt.Errorf("app_id is required")
	case c.AppSecret == "":
		return fmt.Errorf("app_secret or app_secret_env is required")
	}
	def := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	def(&c.ServiceURL, "https://smba.trafficmanager.net/teams/")
	def(&c.BotName, "phei")
	def(&c.LoginURL, "https://login.microsoftonline.com")
	def(&c.GraphURL, "https://graph.microsoft.com/v1.0")
	def(&c.OpenIDURL, "https://login.botframework.com/v1/.well-known/openidconfiguration")
	def(&c.TokenIssuer, "https://api.botframework.com")
	def(&c.ConnectorScope, "https://api.botframework.com/.default")
	c.ServiceURL = strings.TrimSuffix(c.ServiceURL, "/") + "/"
	c.LoginURL = strings.TrimSuffix(c.LoginURL, "/")
	c.GraphURL = strings.TrimSuffix(c.GraphURL, "/")
	return nil
}

func (c *Config) outlook() bool { return c.Outlook.Sender != "" }
