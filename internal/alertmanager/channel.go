package alertmanager

import (
	"fmt"
	"slices"
	"strings"
)

// Channel is a way to reach a receiver.
type Channel struct {
	// Type is the one of the setting: slack for slack_configs.
	Type string
	// Index is the position among the channels of this type.
	Index        int
	SendResolved bool
	// Config is the configuration of the channel, such as Slack.
	Config any
}

// String returns a name such as slack[0].
func (c Channel) String() string { return fmt.Sprintf("%s[%d]", c.Type, c.Index) }

// OpensIncidents tells whether each group of alerts is an incident for the channel: it cannot have
// any other message.
func (c Channel) OpensIncidents() bool {
	return slices.Contains([]string{"incidentio", "jira", "opsgenie", "pagerduty", "victorops"}, c.Type)
}

// Chosen tells whether the alerts of each notification choose who has it, with a template: a message
// for several groups would have no destination, or a wrong one.
func (c Channel) Chosen() bool {
	var to []string
	switch c := c.Config.(type) {
	case Apprise:
		to = []string{c.Key, c.Tag}
	case Email:
		to = []string{c.To}
	case Line:
		to = []string{c.To}
	case Matrix:
		to = []string{c.Room}
	case Mattermost:
		to = []string{c.Channel}
	case NextcloudTalk:
		to = []string{c.Conversation}
	case Ntfy:
		to = []string{c.Topic}
	case Pushover:
		to = []string{string(c.UserKey)}
	case RocketChat:
		to = []string{c.Channel}
	case Signal:
		to = []string{c.To}
	case Slack:
		to = []string{c.Channel}
	case SMS:
		to = []string{c.To}
	case SNS:
		to = []string{c.TopicARN, c.PhoneNumber, c.TargetARN}
	case Webex:
		to = []string{c.RoomID}
	case Webhook:
		to = []string{string(c.URL)}
	case WeChat:
		to = []string{c.ToUser, c.ToParty, c.ToTag}
	case Zulip:
		to = []string{c.Channel, c.To}
	}
	return slices.ContainsFunc(to, func(text string) bool { return strings.Contains(text, "{{") })
}

// LimitOf returns the limit of a channel, or nil. A summary cannot replace the messages of a channel
// whose alerts choose the destination: it has no limit, as an alert must never be lost.
func (r Receiver) LimitOf(c Channel) *Limit {
	if r.Limit == nil || c.Chosen() {
		return nil
	}
	return r.Limit
}

// Channels returns all the channels.
func (r Receiver) Channels() []Channel {
	return slices.Concat(
		list("discord", r.Discord, func(c Discord) bool { return c.SendResolved }),
		list("email", r.Email, func(c Email) bool { return c.SendResolved }),
		list("incidentio", r.Incidentio, func(c Incidentio) bool { return c.SendResolved }),
		list("jira", r.Jira, func(c Jira) bool { return c.SendResolved }),
		list("mattermost", r.Mattermost, func(c Mattermost) bool { return c.SendResolved }),
		list("msteams", r.MSTeams, func(c MSTeams) bool { return c.SendResolved }),
		list("msteamsv2", r.MSTeamsV2, func(c MSTeams) bool { return c.SendResolved }),
		list("opsgenie", r.Opsgenie, func(c Opsgenie) bool { return c.SendResolved }),
		list("pagerduty", r.PagerDuty, func(c PagerDuty) bool { return c.SendResolved }),
		list("pushover", r.Pushover, func(c Pushover) bool { return c.SendResolved }),
		list("rocketchat", r.RocketChat, func(c RocketChat) bool { return c.SendResolved }),
		list("slack", r.Slack, func(c Slack) bool { return c.SendResolved }),
		list("sns", r.SNS, func(c SNS) bool { return c.SendResolved }),
		list("telegram", r.Telegram, func(c Telegram) bool { return c.SendResolved }),
		list("victorops", r.VictorOps, func(c VictorOps) bool { return c.SendResolved }),
		list("webex", r.Webex, func(c Webex) bool { return c.SendResolved }),
		list("webhook", r.Webhook, func(c Webhook) bool { return c.SendResolved }),
		list("wechat", r.WeChat, func(c WeChat) bool { return c.SendResolved }),
		list("apprise", r.Apprise, func(c Apprise) bool { return c.SendResolved }),
		list("dingtalk", r.DingTalk, func(c DingTalk) bool { return c.SendResolved }),
		list("feishu", r.Feishu, func(c Feishu) bool { return c.SendResolved }),
		list("googlechat", r.GoogleChat, func(c GoogleChat) bool { return c.SendResolved }),
		list("gotify", r.Gotify, func(c Gotify) bool { return c.SendResolved }),
		list("line", r.Line, func(c Line) bool { return c.SendResolved }),
		list("matrix", r.Matrix, func(c Matrix) bool { return c.SendResolved }),
		list("nextcloudtalk", r.NextcloudTalk, func(c NextcloudTalk) bool { return c.SendResolved }),
		list("ntfy", r.Ntfy, func(c Ntfy) bool { return c.SendResolved }),
		list("signal", r.Signal, func(c Signal) bool { return c.SendResolved }),
		list("sms", r.SMS, func(c SMS) bool { return c.SendResolved }),
		list("zulip", r.Zulip, func(c Zulip) bool { return c.SendResolved }),
	)
}

func list[T any](kind string, configs []T, sendResolved func(c T) bool) []Channel {
	all := make([]Channel, len(configs))
	for i, c := range configs {
		all[i] = Channel{kind, i, sendResolved(c), c}
	}
	return all
}
