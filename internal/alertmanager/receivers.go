package alertmanager

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	commoncfg "github.com/prometheus/common/config"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Receiver is who gets the notifications of a route. It may have no channel.
type Receiver struct {
	Name   string
	Labels map[string]string
	// Fallback is the receiver to use when a channel of this one fails. It may be empty.
	// Alertmanager does not have it.
	Fallback string
	// Limit is nil without a limit of messages. Alertmanager does not have it.
	Limit      *Limit
	Discord    []Discord
	Email      []Email
	Incidentio []Incidentio
	Jira       []Jira
	Mattermost []Mattermost
	MSTeams    []MSTeams
	MSTeamsV2  []MSTeams
	Opsgenie   []Opsgenie
	PagerDuty  []PagerDuty
	Pushover   []Pushover
	RocketChat []RocketChat
	Slack      []Slack
	SNS        []SNS
	Telegram   []Telegram
	VictorOps  []VictorOps
	Webex      []Webex
	Webhook    []Webhook
	WeChat     []WeChat

	// Alertmanager does not have the next ones.

	Apprise       []Apprise
	DingTalk      []DingTalk
	Feishu        []Feishu
	GoogleChat    []GoogleChat
	Gotify        []Gotify
	Line          []Line
	Matrix        []Matrix
	NextcloudTalk []NextcloudTalk
	Ntfy          []Ntfy
	Signal        []Signal
	SMS           []SMS
	Zulip         []Zulip
}

// The texts of the channels are templates, except when told otherwise. HTTP is never
// nil. A secret is either in a field or in the file named by the next one.

// Discord sends to a Discord webhook.
type Discord struct {
	HTTP           *commoncfg.HTTPClientConfig
	SendResolved   bool   `yaml:"send_resolved"`
	WebhookURL     *URL   `yaml:"webhook_url"`
	WebhookURLFile string `yaml:"webhook_url_file"`
	Content        string `yaml:"content"`
	Title          string `yaml:"title"`
	Message        string `yaml:"message"`
	// Username and AvatarURL are not templates.
	Username  string `yaml:"username"`
	AvatarURL string `yaml:"avatar_url"`
}

// Email sends to an SMTP server.
type Email struct {
	TLS          *commoncfg.TLSConfig
	SendResolved bool   `yaml:"send_resolved"`
	To           string `yaml:"to"`
	From         string `yaml:"from"`
	// The next fields are not templates.
	Hello            string           `yaml:"hello"`
	Smarthost        string           `yaml:"smarthost"`
	AuthUsername     string           `yaml:"auth_username"`
	AuthPassword     commoncfg.Secret `yaml:"auth_password"`
	AuthPasswordFile string           `yaml:"auth_password_file"`
	AuthSecret       commoncfg.Secret `yaml:"auth_secret"`
	AuthSecretFile   string           `yaml:"auth_secret_file"`
	AuthIdentity     string           `yaml:"auth_identity"`
	RequireTLS       *bool            `yaml:"require_tls"`
	// ForceImplicitTLS is nil if the port decides.
	ForceImplicitTLS *bool `yaml:"force_implicit_tls"`
	// Headers have canonical names.
	Headers map[string]string `yaml:"headers"`
	HTML    string            `yaml:"html"`
	Text    string            `yaml:"text"`
	// ThreadByDate is empty without threads, or "none" or "daily".
	ThreadByDate string
}

// MSTeams sends to a Microsoft Teams webhook: a connector, or a workflow for
// msteamsv2, which has no summary.
type MSTeams struct {
	HTTP           *commoncfg.HTTPClientConfig
	SendResolved   bool   `yaml:"send_resolved"`
	WebhookURL     *URL   `yaml:"webhook_url"`
	WebhookURLFile string `yaml:"webhook_url_file"`
	Title          string `yaml:"title"`
	Text           string `yaml:"text"`
	Summary        string
}

// RocketChat sends to a Rocket.Chat server.
type RocketChat struct {
	HTTP         *commoncfg.HTTPClientConfig
	SendResolved bool             `yaml:"send_resolved"`
	APIURL       *URL             `yaml:"api_url"`
	TokenID      commoncfg.Secret `yaml:"token_id"`
	TokenIDFile  string           `yaml:"token_id_file"`
	Token        commoncfg.Secret `yaml:"token"`
	TokenFile    string           `yaml:"token_file"`
	Channel      string           `yaml:"channel"`
	Color        string           `yaml:"color"`
	Title        string           `yaml:"title"`
	TitleLink    string           `yaml:"title_link"`
	Text         string           `yaml:"text"`
	MessageText  string           `yaml:"message_text"`
	ShortFields  bool             `yaml:"short_fields"`
	Emoji        string           `yaml:"emoji"`
	IconURL      string           `yaml:"icon_url"`
	ImageURL     string           `yaml:"image_url"`
	ThumbURL     string           `yaml:"thumb_url"`
	LinkNames    bool             `yaml:"link_names"`
	Fields       []Field
	Actions      []RocketChatAction
}

// Field is a small table cell in a message of Slack or Rocket.Chat.
type Field struct {
	Title string `yaml:"title"`
	Value string `yaml:"value"`
	// Short is nil to use ShortFields.
	Short *bool `yaml:"short"`
}

// RocketChatAction is a button. The names of its settings are those that
// Alertmanager reads, without underscores.
type RocketChatAction struct {
	// Only Text, URL and Msg are templates.
	Type               string `yaml:"type"`
	Text               string `yaml:"text"`
	URL                string `yaml:"url"`
	ImageURL           string `yaml:"imageurl"`
	IsWebView          bool   `yaml:"iswebview"`
	WebviewHeightRatio string `yaml:"webviewheightratio"`
	Msg                string `yaml:"msg"`
	MsgInChatWindow    bool   `yaml:"msginchatwindow"`
	MsgProcessingType  string `yaml:"msgprocessingtype"`
}

// Slack sends to a Slack webhook, or to its API with the token of an app, which is
// then in HTTP.
type Slack struct {
	HTTP                *commoncfg.HTTPClientConfig
	SendResolved        bool             `yaml:"send_resolved"`
	APIURL              *URL             `yaml:"api_url"`
	APIURLFile          string           `yaml:"api_url_file"`
	AppToken            commoncfg.Secret `yaml:"app_token"`
	AppTokenFile        string           `yaml:"app_token_file"`
	AppURL              *URL             `yaml:"app_url"`
	Channel             string           `yaml:"channel"`
	Username            string           `yaml:"username"`
	Color               string           `yaml:"color"`
	Title               string           `yaml:"title"`
	TitleLink           string           `yaml:"title_link"`
	Pretext             string           `yaml:"pretext"`
	Text                string           `yaml:"text"`
	MessageText         string           `yaml:"message_text"`
	ShortFields         bool             `yaml:"short_fields"`
	Footer              string           `yaml:"footer"`
	Fallback            string           `yaml:"fallback"`
	CallbackID          string           `yaml:"callback_id"`
	IconEmoji           string           `yaml:"icon_emoji"`
	IconURL             string           `yaml:"icon_url"`
	ImageURL            string           `yaml:"image_url"`
	ThumbURL            string           `yaml:"thumb_url"`
	LinkNames           bool             `yaml:"link_names"`
	MrkdwnIn            []string         `yaml:"mrkdwn_in"`
	UpdateMessage       bool             `yaml:"update_message"`
	PostUpdatesToThread bool             `yaml:"post_updates_to_thread"`
	Timeout             time.Duration    `yaml:"timeout"`
	Fields              []Field
	Actions             []SlackAction
}

// SlackAction is a button. It has either a URL, or a name with an optional value and
// confirmation.
type SlackAction struct {
	Type    string `yaml:"type"`
	Text    string `yaml:"text"`
	URL     string `yaml:"url"`
	Style   string `yaml:"style"`
	Name    string `yaml:"name"`
	Value   string `yaml:"value"`
	Confirm *SlackConfirmation
}

// SlackConfirmation is the question asked after a click on a button.
type SlackConfirmation struct {
	Text        string `yaml:"text"`
	Title       string `yaml:"title"`
	OkText      string `yaml:"ok_text"`
	DismissText string `yaml:"dismiss_text"`
}

// Telegram sends with a Telegram bot.
type Telegram struct {
	HTTP                 *commoncfg.HTTPClientConfig
	SendResolved         bool             `yaml:"send_resolved"`
	APIURL               *URL             `yaml:"api_url"`
	BotToken             commoncfg.Secret `yaml:"bot_token"`
	BotTokenFile         string           `yaml:"bot_token_file"`
	ChatID               int64            `yaml:"chat_id"`
	ChatIDFile           string           `yaml:"chat_id_file"`
	MessageThreadID      int              `yaml:"message_thread_id"`
	Message              string           `yaml:"message"`
	DisableNotifications bool             `yaml:"disable_notifications"`
	// ParseMode is not a template. If it is HTML, the message is an HTML template.
	ParseMode string        `yaml:"parse_mode"`
	Timeout   time.Duration `yaml:"timeout"`
}

// Webhook sends JSON to any server.
type Webhook struct {
	HTTP         *commoncfg.HTTPClientConfig
	SendResolved bool             `yaml:"send_resolved"`
	URL          commoncfg.Secret `yaml:"url"`
	URLFile      string           `yaml:"url_file"`
	// MaxAlerts is zero without a limit.
	MaxAlerts uint64        `yaml:"max_alerts"`
	Timeout   time.Duration `yaml:"timeout"`
	// Payload replaces the default content. Its texts are templates.
	Payload any `yaml:"payload"`
}

// GoogleChat sends to the webhook of a Google Chat space.
type GoogleChat struct {
	HTTP           *commoncfg.HTTPClientConfig
	SendResolved   bool   `yaml:"send_resolved"`
	WebhookURL     *URL   `yaml:"webhook_url"`
	WebhookURLFile string `yaml:"webhook_url_file"`
	Text           string `yaml:"text"`
	// ThreadKey puts the messages with the same key in a thread. It may be empty.
	ThreadKey string `yaml:"thread_key"`
}

// Gotify sends to a Gotify server, with the token of an application.
type Gotify struct {
	HTTP         *commoncfg.HTTPClientConfig
	SendResolved bool             `yaml:"send_resolved"`
	URL          *URL             `yaml:"url"`
	Token        commoncfg.Secret `yaml:"token"`
	TokenFile    string           `yaml:"token_file"`
	Title        string           `yaml:"title"`
	Message      string           `yaml:"message"`
	// Priority is a number once expanded.
	Priority string `yaml:"priority"`
	ClickURL string `yaml:"click_url"`
	// Markdown is not a template.
	Markdown bool `yaml:"markdown"`
}

// Ntfy sends to a topic of an ntfy server. The token, if any, is in HTTP.
type Ntfy struct {
	HTTP         *commoncfg.HTTPClientConfig
	SendResolved bool             `yaml:"send_resolved"`
	URL          *URL             `yaml:"url"`
	Token        commoncfg.Secret `yaml:"token"`
	TokenFile    string           `yaml:"token_file"`
	Topic        string           `yaml:"topic"`
	Title        string           `yaml:"title"`
	Message      string           `yaml:"message"`
	// Priority is a number from 1 to 5, or its name, once expanded.
	Priority string `yaml:"priority"`
	// Tags are separated by commas. Ntfy shows some of them as emojis.
	Tags     string `yaml:"tags"`
	ClickURL string `yaml:"click_url"`
	IconURL  string `yaml:"icon_url"`
	// Markdown is not a template.
	Markdown bool `yaml:"markdown"`
}

// global has the values used by the receivers that do not set them.
type global struct {
	HTTP                     *commoncfg.HTTPClientConfig
	SMTPTLS                  *commoncfg.TLSConfig
	ResolveTimeout           document.Duration `yaml:"resolve_timeout"`
	SMTPFrom                 string            `yaml:"smtp_from"`
	SMTPHello                string            `yaml:"smtp_hello"`
	SMTPSmarthost            string            `yaml:"smtp_smarthost"`
	SMTPAuthUsername         string            `yaml:"smtp_auth_username"`
	SMTPAuthPassword         commoncfg.Secret  `yaml:"smtp_auth_password"`
	SMTPAuthPasswordFile     string            `yaml:"smtp_auth_password_file"`
	SMTPAuthSecret           commoncfg.Secret  `yaml:"smtp_auth_secret"`
	SMTPAuthSecretFile       string            `yaml:"smtp_auth_secret_file"`
	SMTPAuthIdentity         string            `yaml:"smtp_auth_identity"`
	SMTPRequireTLS           bool              `yaml:"smtp_require_tls"`
	SMTPForceImplicitTLS     *bool             `yaml:"smtp_force_implicit_tls"`
	SlackAPIURL              *URL              `yaml:"slack_api_url"`
	SlackAPIURLFile          string            `yaml:"slack_api_url_file"`
	SlackAppToken            commoncfg.Secret  `yaml:"slack_app_token"`
	SlackAppTokenFile        string            `yaml:"slack_app_token_file"`
	SlackAppURL              *URL              `yaml:"slack_app_url"`
	TelegramAPIURL           *URL              `yaml:"telegram_api_url"`
	TelegramBotToken         commoncfg.Secret  `yaml:"telegram_bot_token"`
	TelegramBotTokenFile     string            `yaml:"telegram_bot_token_file"`
	RocketChatAPIURL         *URL              `yaml:"rocketchat_api_url"`
	RocketChatToken          commoncfg.Secret  `yaml:"rocketchat_token"`
	RocketChatTokenFile      string            `yaml:"rocketchat_token_file"`
	RocketChatTokenID        commoncfg.Secret  `yaml:"rocketchat_token_id"`
	RocketChatTokenIDFile    string            `yaml:"rocketchat_token_id_file"`
	JiraAPIURL               *URL              `yaml:"jira_api_url"`
	PagerDutyURL             *URL              `yaml:"pagerduty_url"`
	OpsgenieAPIURL           *URL              `yaml:"opsgenie_api_url"`
	OpsgenieAPIKey           commoncfg.Secret  `yaml:"opsgenie_api_key"`
	OpsgenieAPIKeyFile       string            `yaml:"opsgenie_api_key_file"`
	VictorOpsAPIURL          *URL              `yaml:"victorops_api_url"`
	VictorOpsAPIKey          commoncfg.Secret  `yaml:"victorops_api_key"`
	VictorOpsAPIKeyFile      string            `yaml:"victorops_api_key_file"`
	WeChatAPIURL             *URL              `yaml:"wechat_api_url"`
	WeChatAPISecret          commoncfg.Secret  `yaml:"wechat_api_secret"`
	WeChatAPISecretFile      string            `yaml:"wechat_api_secret_file"`
	WeChatAPICorpID          string            `yaml:"wechat_api_corp_id"`
	WebexAPIURL              *URL              `yaml:"webex_api_url"`
	MattermostWebhookURL     *URL              `yaml:"mattermost_webhook_url"`
	MattermostWebhookURLFile string            `yaml:"mattermost_webhook_url_file"`
	GotifyURL                *URL              `yaml:"gotify_url"`
	GotifyToken              commoncfg.Secret  `yaml:"gotify_token"`
	GotifyTokenFile          string            `yaml:"gotify_token_file"`
	NtfyURL                  *URL              `yaml:"ntfy_url"`
	NtfyToken                commoncfg.Secret  `yaml:"ntfy_token"`
	NtfyTokenFile            string            `yaml:"ntfy_token_file"`
	MatrixURL                *URL              `yaml:"matrix_url"`
	MatrixAccessToken        commoncfg.Secret  `yaml:"matrix_access_token"`
	MatrixAccessTokenFile    string            `yaml:"matrix_access_token_file"`
	ZulipURL                 *URL              `yaml:"zulip_url"`
	ZulipBotEmail            string            `yaml:"zulip_bot_email"`
	ZulipAPIKey              commoncfg.Secret  `yaml:"zulip_api_key"`
	ZulipAPIKeyFile          string            `yaml:"zulip_api_key_file"`
	SignalURL                *URL              `yaml:"signal_url"`
	SignalNumber             string            `yaml:"signal_number"`
	NextcloudURL             *URL              `yaml:"nextcloud_url"`
	NextcloudUsername        string            `yaml:"nextcloud_username"`
	NextcloudPassword        commoncfg.Secret  `yaml:"nextcloud_password"`
	NextcloudPasswordFile    string            `yaml:"nextcloud_password_file"`
	AppriseURL               *URL              `yaml:"apprise_url"`
	LineAccessToken          commoncfg.Secret  `yaml:"line_access_token"`
	LineAccessTokenFile      string            `yaml:"line_access_token_file"`
}

const slackMessageURL = "https://slack.com/api/chat.postMessage"

func mustURL(text string) *URL {
	u := &URL{}
	if err := u.UnmarshalYAML(&yaml.Node{Kind: yaml.ScalarNode, Value: text}); err != nil {
		panic(err)
	}
	return u
}

func (p *parser) readGlobal(n *yaml.Node) {
	defaultHTTP := commoncfg.DefaultHTTPClientConfig
	g := &p.global
	// These addresses may be null in the file, but are required.
	addresses := map[**URL]*URL{
		&g.SlackAppURL:      mustURL(slackMessageURL),
		&g.TelegramAPIURL:   mustURL("https://api.telegram.org"),
		&g.RocketChatAPIURL: mustURL("https://open.rocket.chat/"),
		&g.PagerDutyURL:     mustURL("https://events.pagerduty.com/v2/enqueue"),
		&g.OpsgenieAPIURL:   mustURL("https://api.opsgenie.com/"),
		&g.VictorOpsAPIURL:  mustURL("https://alert.victorops.com/integrations/generic/20131114/alert/"),
		&g.WeChatAPIURL:     mustURL("https://qyapi.weixin.qq.com/cgi-bin/"),
		&g.WebexAPIURL:      mustURL("https://webexapis.com/v1/messages"),
		&g.NtfyURL:          mustURL("https://ntfy.sh"),
	}
	*g = global{
		HTTP: &defaultHTTP, SMTPTLS: &commoncfg.TLSConfig{},
		ResolveTimeout: document.Duration(5 * time.Minute),
		SMTPHello:      "localhost", SMTPRequireTLS: true,
	}
	defer func() {
		for address, value := range addresses {
			*address = cmp.Or(*address, value)
		}
	}()
	if document.IsNull(document.Resolve(n)) {
		return
	}
	p.Context = "global"
	defer func() { p.Context = "" }()
	var http, smtpTLS *yaml.Node
	found := p.Struct(n, "global", g, map[string]any{"http_config": &http, "smtp_tls_config": &smtpTLS})
	p.NotNegative(found["resolve_timeout"], "resolve_timeout", g.ResolveTimeout < 0)
	g.HTTP = cmp.Or(p.http(http), g.HTTP)
	g.SMTPTLS = cmp.Or(p.tls(smtpTLS, "smtp_tls_config"), g.SMTPTLS)
	p.address(found["smtp_smarthost"], "smtp_smarthost", g.SMTPSmarthost)
	for _, name := range []string{
		"smtp_auth_password", "smtp_auth_secret", "slack_api_url", "slack_app_token",
		"telegram_bot_token", "rocketchat_token", "rocketchat_token_id",
		"opsgenie_api_key", "victorops_api_key", "wechat_api_secret", "mattermost_webhook_url",
		"gotify_token", "ntfy_token", "matrix_access_token", "zulip_api_key", "nextcloud_password", "line_access_token",
	} {
		p.orFile(found, name)
	}
	if app := first(found, "slack_app_token", "slack_app_token_file"); app != nil && first(found, "slack_api_url", "slack_api_url_file") != nil {
		// Both are accepted by Alertmanager if the addresses are the same.
		if g.SlackAPIURL == nil || g.SlackAPIURL.String() != cmp.Or(g.SlackAppURL, addresses[&g.SlackAppURL]).String() {
			p.Errorf(app, "slack_app_token cannot be used with slack_api_url")
		}
	}
}

func (p *parser) address(n *yaml.Node, name, value string) {
	if value == "" {
		return
	}
	if _, port, err := net.SplitHostPort(value); err != nil || port == "" {
		p.Errorf(n, "invalid %s, want host:port", name)
	}
}

// first returns the first field that has a value.
func first(found map[string]*yaml.Node, names ...string) *yaml.Node {
	for _, name := range names {
		if n := document.Resolve(found[name]); !document.IsNull(n) && (n.Kind != yaml.ScalarNode || n.Value != "") {
			return n
		}
	}
	return nil
}

// orFile reports a value given both directly and in a file.
func (p *parser) orFile(found map[string]*yaml.Node, name string) {
	if file := first(found, name+"_file"); file != nil && first(found, name) != nil {
		p.Errorf(file, "%s_file cannot be used with %s", name, name)
	}
}

// Limit is how many messages each channel of a receiver sends at most in a period. A summary
// replaces the next ones.
type Limit struct {
	Messages int
	Within   time.Duration
	// Summary is the least time between two summaries.
	Summary time.Duration
}

const (
	maxLimit       = 1000
	defaultSummary = 15 * time.Minute
)

// limit reads the limit of a receiver, once its channels are known.
func (p *parser) limit(n *yaml.Node, r Receiver) *Limit {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	var (
		l               Limit
		within, summary document.Duration
	)
	found := p.Fields(n, "limit", map[string]any{"messages": &l.Messages, "within": &within, "summary": &summary})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return nil
	}
	l.Within, l.Summary = time.Duration(within), time.Duration(summary)
	switch {
	case found["messages"] == nil:
		p.Errorf(n, "messages is required in limit")
	case l.Messages < 1 || l.Messages > maxLimit:
		p.Errorf(found["messages"], "messages must be from 1 to %d", maxLimit)
	}
	switch {
	case found["within"] == nil:
		p.Errorf(n, "within is required in limit")
	case l.Within < time.Second:
		p.Errorf(found["within"], "within must be at least 1s")
	}
	if found["summary"] == nil {
		l.Summary = min(defaultSummary, l.Within)
	} else if l.Summary < time.Second {
		p.Errorf(found["summary"], "summary must be at least 1s")
	}
	for _, c := range r.Channels() {
		if c.OpensIncidents() {
			p.Errorf(n, "%s_configs opens an incident for each group of alerts, which a summary cannot replace: use another receiver for it, without limit", c.Type)
		}
	}
	return &l
}

var channelTypes = []string{
	"discord", "email", "incidentio", "jira", "mattermost", "msteams", "msteamsv2", "opsgenie", "pagerduty", "pushover", "rocketchat",
	"slack", "sns", "telegram", "victorops", "webex", "webhook", "wechat",
	"apprise", "dingtalk", "feishu", "googlechat", "gotify", "line", "matrix", "nextcloudtalk", "ntfy", "signal", "sms", "zulip",
}

func (p *parser) readReceivers(n *yaml.Node) {
	own := map[string]bool{}
	defer func() {
		maps.Copy(p.receivers, own)
		p.Context = ""
	}()
	for i, item := range p.Items(n, "receivers") {
		var (
			r          Receiver
			labels     *yaml.Node
			limit      *yaml.Node
			nodes      = map[string]**yaml.Node{}
			targets    = map[string]any{"name": &r.Name, "labels": &labels, "fallback": &r.Fallback, "limit": &limit}
			receiverID = fmt.Sprintf("receivers[%d]", i)
		)
		if name := p.Peek(item, "name"); name != "" {
			receiverID = fmt.Sprintf("receiver %q", name)
		}
		p.Context = receiverID
		if name := p.Peek(item, "name"); p.receivers[name] && !own[name] {
			// The file with priority has it.
			own[name] = true
			p.result.Replaced = append(p.result.Replaced, receiverID)
			continue
		}
		for _, kind := range channelTypes {
			nodes[kind] = new(*yaml.Node)
			targets[kind+"_configs"] = nodes[kind]
		}
		found := p.Fields(item, "receiver", targets)
		switch {
		case r.Name == "":
			p.Errorf(item, "name is required")
		case own[r.Name]:
			p.Errorf(item, "the name is used twice")
		}
		own[r.Name] = true
		r.Labels = p.Names(labels, "label", nil)
		if name, ok := r.Labels["name"]; ok && name != r.Name {
			p.Errorf(labels, "the label \"name\" must be the name of the receiver")
		}
		// each calls f for each element of a list of channels.
		each := func(kind string, f func(n *yaml.Node)) {
			for i, n := range p.Items(*nodes[kind], kind+"_configs") {
				p.Context = fmt.Sprintf("%s: %s_configs[%d]", receiverID, kind, i)
				if document.Resolve(n).Kind != yaml.MappingNode {
					p.Errorf(n, "%s_configs must be a list of mappings", kind)
					continue
				}
				f(n)
			}
			p.Context = receiverID
		}
		each("discord", func(n *yaml.Node) { r.Discord = append(r.Discord, p.discord(n)) })
		each("email", func(n *yaml.Node) { r.Email = append(r.Email, p.email(n)) })
		each("incidentio", func(n *yaml.Node) { r.Incidentio = append(r.Incidentio, p.incidentio(n)) })
		each("jira", func(n *yaml.Node) { r.Jira = append(r.Jira, p.jira(n)) })
		each("mattermost", func(n *yaml.Node) { r.Mattermost = append(r.Mattermost, p.mattermost(n)) })
		each("msteams", func(n *yaml.Node) { r.MSTeams = append(r.MSTeams, p.msteams(n, "msteams")) })
		each("msteamsv2", func(n *yaml.Node) { r.MSTeamsV2 = append(r.MSTeamsV2, p.msteams(n, "msteamsv2")) })
		each("opsgenie", func(n *yaml.Node) { r.Opsgenie = append(r.Opsgenie, p.opsgenie(n)) })
		each("pagerduty", func(n *yaml.Node) { r.PagerDuty = append(r.PagerDuty, p.pagerduty(n)) })
		each("pushover", func(n *yaml.Node) { r.Pushover = append(r.Pushover, p.pushover(n)) })
		each("rocketchat", func(n *yaml.Node) { r.RocketChat = append(r.RocketChat, p.rocketchat(n)) })
		each("slack", func(n *yaml.Node) { r.Slack = append(r.Slack, p.slack(n)) })
		each("sns", func(n *yaml.Node) { r.SNS = append(r.SNS, p.sns(n)) })
		each("telegram", func(n *yaml.Node) { r.Telegram = append(r.Telegram, p.telegram(n)) })
		each("victorops", func(n *yaml.Node) { r.VictorOps = append(r.VictorOps, p.victorops(n)) })
		each("webex", func(n *yaml.Node) { r.Webex = append(r.Webex, p.webex(n)) })
		each("webhook", func(n *yaml.Node) { r.Webhook = append(r.Webhook, p.webhook(n)) })
		each("wechat", func(n *yaml.Node) { r.WeChat = append(r.WeChat, p.wechat(n)) })
		each("apprise", func(n *yaml.Node) { r.Apprise = append(r.Apprise, p.apprise(n)) })
		each("dingtalk", func(n *yaml.Node) { r.DingTalk = append(r.DingTalk, p.dingtalk(n)) })
		each("feishu", func(n *yaml.Node) { r.Feishu = append(r.Feishu, p.feishu(n)) })
		each("googlechat", func(n *yaml.Node) { r.GoogleChat = append(r.GoogleChat, p.googlechat(n)) })
		each("gotify", func(n *yaml.Node) { r.Gotify = append(r.Gotify, p.gotify(n)) })
		each("line", func(n *yaml.Node) { r.Line = append(r.Line, p.line(n)) })
		each("matrix", func(n *yaml.Node) { r.Matrix = append(r.Matrix, p.matrix(n)) })
		each("nextcloudtalk", func(n *yaml.Node) { r.NextcloudTalk = append(r.NextcloudTalk, p.nextcloudtalk(n)) })
		each("ntfy", func(n *yaml.Node) { r.Ntfy = append(r.Ntfy, p.ntfy(n)) })
		each("signal", func(n *yaml.Node) { r.Signal = append(r.Signal, p.signal(n)) })
		each("sms", func(n *yaml.Node) { r.SMS = append(r.SMS, p.sms(n)) })
		each("zulip", func(n *yaml.Node) { r.Zulip = append(r.Zulip, p.zulip(n)) })
		r.Limit = p.limit(limit, r)
		p.result.Receivers = append(p.result.Receivers, r)
		if r.Fallback != "" {
			p.fallbacks[r.Name] = found["fallback"]
		}
	}
}

// channel reads the settings of a channel. The named fields are templates.
func (p *parser) channel(n *yaml.Node, kind string, target any, http **commoncfg.HTTPClientConfig, more map[string]any, texts ...string) map[string]*yaml.Node {
	if more == nil {
		more = map[string]any{}
	}
	var httpNode *yaml.Node
	if http != nil {
		more["http_config"] = &httpNode
	}
	found := p.Struct(n, kind+"_configs", target, more)
	if http != nil {
		*http = p.http(httpNode)
		if *http == nil {
			inherited := *p.global.HTTP
			*http = &inherited
		}
	}
	p.texts(found, texts...)
	return found
}

func (p *parser) texts(found map[string]*yaml.Node, names ...string) {
	for _, name := range names {
		p.templates.check(p, found[name], name)
	}
}

// oneOf reports a value that is missing, or given twice.
func (p *parser) oneOf(n *yaml.Node, found map[string]*yaml.Node, name string) {
	p.orFile(found, name)
	if first(found, name, name+"_file") == nil {
		p.Errorf(n, "%s or %s_file is required", name, name)
	}
}

func (p *parser) discord(n *yaml.Node) Discord {
	c := Discord{SendResolved: true, Title: use("discord.default.title"), Message: p.body("discord.default.message")}
	found := p.channel(n, "discord", &c, &c.HTTP, nil, "content", "title", "message")
	p.oneOf(n, found, "webhook_url")
	return c
}

func use(name string) string { return `{{ template "` + name + `" . }}` }

func (p *parser) msteams(n *yaml.Node, kind string) MSTeams {
	c := MSTeams{SendResolved: true, Title: use(kind + ".default.title"), Text: p.body(kind + ".default.text")}
	more := map[string]any{}
	if kind == "msteams" {
		c.Summary = use("msteams.default.summary")
		more["summary"] = &c.Summary
	}
	found := p.channel(n, kind, &c, &c.HTTP, more, "title", "text", "summary")
	if kind == "msteamsv2" && c.HTTP.ProxyURL.URL == nil {
		// Only this channel takes the global proxy when it has its own settings.
		c.HTTP.ProxyURL = p.global.HTTP.ProxyURL
	}
	p.oneOf(n, found, "webhook_url")
	return c
}

func (p *parser) email(n *yaml.Node) Email {
	c := Email{HTML: p.body("email.default.html")}
	var (
		tls, threading *yaml.Node
		threads        struct {
			Enabled      bool   `yaml:"enabled"`
			ThreadByDate string `yaml:"thread_by_date"`
		}
	)
	found := p.channel(n, "email", &c, nil, map[string]any{"tls_config": &tls, "threading": &threading}, "to", "from", "html", "text")
	g := &p.global
	c.TLS = cmp.Or(p.tls(tls, "tls_config"), g.SMTPTLS)
	if c.To == "" {
		p.Errorf(n, "to is required")
	}
	p.orFile(found, "auth_password")
	p.orFile(found, "auth_secret")
	p.address(found["smarthost"], "smarthost", c.Smarthost)
	c.Smarthost = cmp.Or(c.Smarthost, g.SMTPSmarthost)
	if c.Smarthost == "" {
		p.Errorf(n, "smarthost is required, here or as smtp_smarthost in global")
	}
	c.From = cmp.Or(c.From, g.SMTPFrom)
	if c.From == "" {
		p.Errorf(n, "from is required, here or as smtp_from in global")
	}
	c.Hello = cmp.Or(c.Hello, g.SMTPHello)
	c.AuthUsername = cmp.Or(c.AuthUsername, g.SMTPAuthUsername)
	c.AuthIdentity = cmp.Or(c.AuthIdentity, g.SMTPAuthIdentity)
	inherit(&c.AuthPassword, &c.AuthPasswordFile, g.SMTPAuthPassword, g.SMTPAuthPasswordFile)
	inherit(&c.AuthSecret, &c.AuthSecretFile, g.SMTPAuthSecret, g.SMTPAuthSecretFile)
	c.RequireTLS = cmp.Or(c.RequireTLS, &g.SMTPRequireTLS)
	c.ForceImplicitTLS = cmp.Or(c.ForceImplicitTLS, g.SMTPForceImplicitTLS)

	headers := map[string]string{}
	for name, value := range c.Headers {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if _, exists := headers[canonical]; exists {
			p.Errorf(found["headers"], "header %q is defined twice", canonical)
		}
		headers[canonical] = value
	}
	c.Headers = headers
	for name, n := range document.Children(found["headers"]) {
		p.templates.check(p, n, "header "+name)
	}
	if !document.IsNull(document.Resolve(threading)) {
		p.Struct(threading, "threading", &threads, nil)
	}
	if threads.Enabled {
		c.ThreadByDate = threads.ThreadByDate
		if c.ThreadByDate != "none" && c.ThreadByDate != "daily" {
			p.Errorf(threading, "thread_by_date must be none or daily")
		}
		for _, name := range []string{"References", "In-Reply-To"} {
			if _, exists := headers[name]; exists {
				p.Errorf(found["headers"], "the header %s cannot be used with threading", name)
			}
		}
	}
	return c
}

// inherit uses the global secret if there is none.
func inherit(value *commoncfg.Secret, file *string, global commoncfg.Secret, globalFile string) {
	if *value == "" && *file == "" {
		*value, *file = global, globalFile
	}
}

func (p *parser) rocketchat(n *yaml.Node) RocketChat {
	c := RocketChat{
		Color: `{{ if eq .Status "firing" }}red{{ else }}green{{ end }}`,
		Emoji: use("rocketchat.default.emoji"), IconURL: use("rocketchat.default.iconurl"), Text: p.body("rocketchat.default.text"),
		Title: use("rocketchat.default.title"), TitleLink: use("rocketchat.default.titlelink"),
	}
	var fields, actions *yaml.Node
	found := p.channel(n, "rocketchat", &c, &c.HTTP, map[string]any{"fields": &fields, "actions": &actions},
		"channel", "color", "title", "title_link", "text", "message_text", "emoji", "icon_url", "image_url", "thumb_url")
	g := &p.global
	c.APIURL = cmp.Or(c.APIURL, g.RocketChatAPIURL)
	p.orFile(found, "token")
	p.orFile(found, "token_id")
	inherit(&c.Token, &c.TokenFile, g.RocketChatToken, g.RocketChatTokenFile)
	inherit(&c.TokenID, &c.TokenIDFile, g.RocketChatTokenID, g.RocketChatTokenIDFile)
	if c.Token == "" && c.TokenFile == "" {
		p.Errorf(n, "token is required, here or as rocketchat_token in global")
	}
	if c.TokenID == "" && c.TokenIDFile == "" {
		p.Errorf(n, "token_id is required, here or as rocketchat_token_id in global")
	}
	c.Fields = p.fields(fields, false)
	for _, item := range p.Items(actions, "actions") {
		var action RocketChatAction
		p.texts(p.Struct(item, "actions", &action, nil), "text", "url", "msg")
		c.Actions = append(c.Actions, action)
	}
	return c
}

func (p *parser) fields(n *yaml.Node, required bool) []Field {
	var fields []Field
	for _, item := range p.Items(n, "fields") {
		var field Field
		p.texts(p.Struct(item, "fields", &field, nil), "title", "value")
		if required && (field.Title == "" || field.Value == "") {
			p.Errorf(item, "title and value are required in fields")
		}
		fields = append(fields, field)
	}
	return fields
}

func (p *parser) slack(n *yaml.Node) Slack {
	c := Slack{
		Color: use("slack.default.color"), Username: use("slack.default.username"), Title: use("slack.default.title"),
		TitleLink: use("slack.default.titlelink"), IconEmoji: use("slack.default.iconemoji"), IconURL: use("slack.default.iconurl"),
		Pretext: use("slack.default.pretext"), Text: p.body("slack.default.text"), Fallback: use("slack.default.fallback"),
		CallbackID: use("slack.default.callbackid"), Footer: use("slack.default.footer"),
	}
	var fields, actions *yaml.Node
	found := p.channel(n, "slack", &c, &c.HTTP, map[string]any{"fields": &fields, "actions": &actions},
		"channel", "username", "color", "title", "title_link", "pretext", "text", "message_text", "footer", "fallback",
		"callback_id", "icon_emoji", "icon_url", "image_url", "thumb_url")
	p.NotNegative(found["timeout"], "timeout", c.Timeout < 0)
	p.orFile(found, "api_url")
	p.orFile(found, "app_token")
	if app := first(found, "app_token", "app_token_file"); app != nil && first(found, "api_url", "api_url_file") != nil {
		p.Errorf(app, "app_token cannot be used with api_url")
	}
	p.slackAddress(n, &c)
	for option, enabled := range map[string]bool{"update_message": c.UpdateMessage, "post_updates_to_thread": c.PostUpdatesToThread} {
		if enabled && (c.APIURL == nil && c.APIURLFile != "" || c.APIURL != nil && c.APIURL.String() != slackMessageURL) {
			p.Errorf(found[option], "%s requires the token of an app: set app_token, or api_url to %s", option, slackMessageURL)
		}
	}
	c.Fields = p.fields(fields, true)
	for _, item := range p.Items(actions, "actions") {
		c.Actions = append(c.Actions, p.slackAction(item))
	}
	return c
}

// slackAddress chooses between a webhook and the API, from the settings of the
// receiver and the global ones.
func (p *parser) slackAddress(n *yaml.Node, c *Slack) {
	g := &p.global
	c.AppURL = cmp.Or(c.AppURL, g.SlackAppURL)
	if c.HTTP.Authorization == nil && c.APIURL == nil && c.APIURLFile == "" {
		inherit(&c.AppToken, &c.AppTokenFile, g.SlackAppToken, g.SlackAppTokenFile)
	}
	if c.APIURL == nil && c.APIURLFile == "" {
		c.APIURL, c.APIURLFile = g.SlackAPIURL, g.SlackAPIURLFile
	}
	if c.AppToken == "" && c.AppTokenFile == "" {
		if c.APIURL == nil && c.APIURLFile == "" {
			p.Errorf(n, "api_url or app_token is required, here or as slack_api_url or slack_app_token in global")
		}
		return
	}
	if c.HTTP.Authorization != nil {
		p.Errorf(n, "app_token cannot be used with authorization in http_config")
	}
	// Unlike the other files of the channels, this one starts from the directory of the
	// configuration, as in Alertmanager.
	c.AppTokenFile = commoncfg.JoinDir(p.directory, c.AppTokenFile)
	c.HTTP.Authorization = &commoncfg.Authorization{Type: "Bearer", Credentials: c.AppToken, CredentialsFile: c.AppTokenFile}
	c.APIURL = c.AppURL
}

func (p *parser) slackAction(n *yaml.Node) SlackAction {
	var (
		action  SlackAction
		confirm *yaml.Node
	)
	p.texts(p.Struct(n, "actions", &action, map[string]any{"confirm": &confirm}), "type", "text", "url", "style", "name", "value")
	if action.Type == "" || action.Text == "" {
		p.Errorf(n, "type and text are required in actions")
	}
	if !document.IsNull(document.Resolve(confirm)) {
		action.Confirm = &SlackConfirmation{}
		p.texts(p.Struct(confirm, "confirm", action.Confirm, nil), "text", "title", "ok_text", "dismiss_text")
		if action.Confirm.Text == "" {
			p.Errorf(confirm, "text is required in confirm")
		}
	}
	switch {
	case action.URL != "":
		// Slack does not use them for a link.
		action.Name, action.Value, action.Confirm = "", "", nil
	case action.Name == "":
		p.Errorf(n, "url or name is required in actions")
	}
	return action
}

func (p *parser) telegram(n *yaml.Node) Telegram {
	c := Telegram{SendResolved: true, Message: p.body("telegram.default.message"), ParseMode: "HTML"}
	found := p.channel(n, "telegram", &c, &c.HTTP, nil, "message")
	p.NotNegative(found["timeout"], "timeout", c.Timeout < 0)
	g := &p.global
	c.APIURL = cmp.Or(c.APIURL, g.TelegramAPIURL)
	p.orFile(found, "bot_token")
	inherit(&c.BotToken, &c.BotTokenFile, g.TelegramBotToken, g.TelegramBotTokenFile)
	if c.BotToken == "" && c.BotTokenFile == "" {
		p.Errorf(n, "bot_token is required, here or as telegram_bot_token in global")
	}
	switch {
	case c.ChatID == 0 && c.ChatIDFile == "":
		if first(found, "chat_id") == nil || document.Resolve(found["chat_id"]).Value == "0" {
			p.Errorf(n, "chat_id or chat_id_file is required")
		}
	case c.ChatID != 0 && c.ChatIDFile != "":
		p.Errorf(found["chat_id_file"], "chat_id_file cannot be used with chat_id")
	}
	if !slices.Contains([]string{"", "Markdown", "MarkdownV2", "HTML"}, c.ParseMode) {
		p.Errorf(found["parse_mode"], "parse_mode must be Markdown, MarkdownV2, HTML or empty")
	}
	return c
}

func (p *parser) webhook(n *yaml.Node) Webhook {
	c := Webhook{SendResolved: true}
	found := p.channel(n, "webhook", &c, &c.HTTP, nil)
	p.NotNegative(found["timeout"], "timeout", c.Timeout < 0)
	p.oneOf(n, found, "url")
	if address := document.Resolve(found["url"]); c.URL != "" {
		if strings.Contains(string(c.URL), "{{") {
			p.templates.checkSecret(p, address, "url")
		} else if err := (&URL{}).UnmarshalYAML(address); err != nil {
			p.FieldError(address, "url", err)
		}
	}
	p.payload(found["payload"], "payload")
	return c
}

// payload checks all the texts of a value.
func (p *parser) payload(n *yaml.Node, what string) {
	n = document.Resolve(n)
	if n == nil {
		return
	}
	p.templates.check(p, n, what)
	for _, child := range n.Content {
		p.payload(child, what)
	}
}

func (p *parser) googlechat(n *yaml.Node) GoogleChat {
	c := GoogleChat{SendResolved: true, Text: use("googlechat.default.text")}
	found := p.channel(n, "googlechat", &c, &c.HTTP, nil, "text", "thread_key")
	p.oneOf(n, found, "webhook_url")
	return c
}

func (p *parser) gotify(n *yaml.Node) Gotify {
	c := Gotify{SendResolved: true, Title: use("gotify.default.title"), Message: use("gotify.default.message"), Priority: "5"}
	found := p.channel(n, "gotify", &c, &c.HTTP, nil, "title", "message", "priority", "click_url")
	g := &p.global
	p.orFile(found, "token")
	if p.server(n, &c.URL, g.GotifyURL, "gotify_url") {
		inherit(&c.Token, &c.TokenFile, g.GotifyToken, g.GotifyTokenFile)
	}
	if c.Token == "" && c.TokenFile == "" {
		p.Errorf(n, "token is required, here or as gotify_token in global, for the same server")
	}
	if _, err := strconv.ParseUint(c.Priority, 10, 31); err != nil && !strings.Contains(c.Priority, "{{") {
		p.Errorf(cmp.Or(found["priority"], n), "priority must be a positive number")
	}
	return c
}

var ntfyPriorities = []string{"1", "2", "3", "4", "5", "min", "low", "default", "high", "max", "urgent"}

func (p *parser) ntfy(n *yaml.Node) Ntfy {
	c := Ntfy{SendResolved: true, Title: use("ntfy.default.title"), Message: use("ntfy.default.message"), Priority: "default", Tags: use("ntfy.default.tags")}
	found := p.channel(n, "ntfy", &c, &c.HTTP, nil, "topic", "title", "message", "priority", "tags", "click_url", "icon_url")
	g := &p.global
	same := p.server(n, &c.URL, g.NtfyURL, "ntfy_url")
	if c.Topic == "" {
		p.Errorf(n, "topic is required")
	}
	p.orFile(found, "token")
	if http := found["http_config"]; same && (document.IsNull(document.Resolve(http)) || !ownAuthentication(c.HTTP)) {
		// The global token is not for another server, nor needed with another
		// authentication.
		inherit(&c.Token, &c.TokenFile, g.NtfyToken, g.NtfyTokenFile)
	}
	if c.Token != "" || c.TokenFile != "" {
		p.bearer(n, found["http_config"], "token", c.HTTP, c.Token, c.TokenFile)
	}
	if !strings.Contains(c.Priority, "{{") && !slices.Contains(ntfyPriorities, c.Priority) {
		p.Errorf(cmp.Or(found["priority"], n), "priority must be one of: %s", strings.Join(ntfyPriorities, ", "))
	}
	return c
}
