package tenderduty

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PagerDuty/go-pagerduty"
	dash "github.com/Silk-Nodes/tenderduty/v2/td2/dashboard"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type alertMsg struct {
	pd   bool
	disc bool
	tg   bool
	slk  bool

	severity string
	resolved bool
	chain    string
	chainId  string
	message  string
	text     string // what the chat message says when it differs from message, the alarm key
	uniqueId string
	key      string

	tgChannel  string
	tgKey      string
	tgMentions string

	discHook     string
	discMentions string

	slkHook     string
	slkMentions string
}

type notifyDest uint8

const (
	pd notifyDest = iota
	tg
	di
	slk
)

type alarmCache struct {
	SentPdAlarms   map[string]time.Time            `json:"sent_pd_alarms"`
	SentTgAlarms   map[string]time.Time            `json:"sent_tg_alarms"`
	SentDiAlarms   map[string]time.Time            `json:"sent_di_alarms"`
	SentSlkAlarms  map[string]time.Time            `json:"sent_slk_alarms"`
	AllAlarms      map[string]map[string]alarmInfo `json:"sent_all_alarms"`
	flappingAlarms map[string]map[string]time.Time
	notifyMux      sync.RWMutex
}

// alarmInfo is an open alarm as the dashboard, the state file and the exporter see it.
type alarmInfo struct {
	Since    time.Time `json:"since"`
	Severity string    `json:"severity,omitempty"`
	Id       string    `json:"id,omitempty"` // the id it was raised under, to resolve it once its chain has left the config
}

// UnmarshalJSON also reads the bare timestamp that state files written before the severity was kept hold.
func (a *alarmInfo) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &a.Since)
	}
	type plain alarmInfo
	return json.Unmarshal(b, (*plain)(a))
}

func (a *alarmCache) getCount(chain string) int {
	a.notifyMux.RLock()
	defer a.notifyMux.RUnlock()
	return len(a.AllAlarms[chain]) // len of a nil map is 0
}

// dedupKey scopes the sent-alarm maps to one chain, so the same text on two chains (the jailed alert for a moniker
// used on both, or a stalled chain watched by two entries) never satisfies or clears the other's alarm.
func dedupKey(msg *alertMsg) string { return msg.chain + "\x00" + msg.message }

// notifyClient is shared by the chat webhooks; a stalled endpoint gives up after 30s instead of holding a goroutine.
var notifyClient = &http.Client{Timeout: 30 * time.Second}

// sendErr strips the request URL from a transport error, since for a webhook or bot the URL is the secret, and
// blanks any other secret named. Logs reach the dashboard feed, so this runs before every log of a send failure.
func sendErr(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	s := err.Error()
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	return errors.New(s)
}

// discordEsc and slackEsc neutralise the markup each service parses in text a node or a chain account chose.
var discordEsc = strings.NewReplacer("\\", "\\\\", "*", "\\*", "_", "\\_", "~", "\\~", "`", "\\`", "|", "\\|", "[", "\\[", "]", "\\]", "<", "\\<", ">", "\\>", "@", "@\u200b")
var slackEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// alarms is used to prevent double notifications. TODO: save on exit / load on start
var alarms = &alarmCache{
	SentPdAlarms:   make(map[string]time.Time),
	SentTgAlarms:   make(map[string]time.Time),
	SentDiAlarms:   make(map[string]time.Time),
	SentSlkAlarms:  make(map[string]time.Time),
	AllAlarms:      make(map[string]map[string]alarmInfo),
	flappingAlarms: make(map[string]map[string]time.Time),
	notifyMux:      sync.RWMutex{},
}

func shouldNotify(msg *alertMsg, dest notifyDest) bool {
	alarms.notifyMux.Lock()
	defer alarms.notifyMux.Unlock()
	var whichMap map[string]time.Time
	var service string
	switch dest {
	case pd:
		whichMap = alarms.SentPdAlarms
		service = "PagerDuty"
	case tg:
		whichMap = alarms.SentTgAlarms
		service = "Telegram"
	case di:
		whichMap = alarms.SentDiAlarms
		service = "Discord"
	case slk:
		whichMap = alarms.SentSlkAlarms
		service = "Slack"
	}

	key := dedupKey(msg)
	switch {
	case !whichMap[key].IsZero() && !msg.resolved:
		// already sent this alert
		return false
	case !whichMap[key].IsZero() && msg.resolved:
		// alarm is cleared
		delete(whichMap, key)
		l(fmt.Sprintf("💜 Resolved     alarm on %s (%s) - notifying %s", msg.chain, msg.message, service))
		return true
	case msg.resolved:
		// it looks like we got a duplicate resolution or suppressed it. Note it and move on:
		l(fmt.Sprintf("😕 Not clearing alarm on %s (%s) - no corresponding alert %s", msg.chain, msg.message, service))
		return false
	}

	// check if the alarm is flapping, if we sent the same alert in the last five minutes, show a warning but don't alert
	if alarms.flappingAlarms[msg.chain] == nil {
		alarms.flappingAlarms[msg.chain] = make(map[string]time.Time)
	}

	// for pagerduty we perform some basic flap detection
	if dest == pd && msg.pd && alarms.flappingAlarms[msg.chain][msg.message].After(time.Now().Add(-5*time.Minute)) {
		l("🛑 flapping detected - suppressing pagerduty notification:", msg.chain, msg.message)
		return false
	} else if dest == pd && msg.pd {
		alarms.flappingAlarms[msg.chain][msg.message] = time.Now()
	}

	l(fmt.Sprintf("🚨 ALERT        new alarm on %s (%s) - notifying %s", msg.chain, msg.message, service))
	whichMap[key] = time.Now()
	return true
}

func notifySlack(msg *alertMsg) (err error) {
	if !msg.slk {
		return
	}
	if !shouldNotify(msg, slk) {
		return
	}
	data, err := json.Marshal(buildSlackMessage(msg))
	if err != nil {
		return
	}

	req, err := http.NewRequest("POST", msg.slkHook, bytes.NewBuffer(data))
	if err != nil {
		return
	}

	resp, err := notifyClient.Do(req)
	if err != nil {
		return sendErr(err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("could not notify slack for %s got %d response", msg.chain, resp.StatusCode)
	}

	return
}

type SlackMessage struct {
	Text        string       `json:"text"`
	Attachments []Attachment `json:"attachments"`
}

type Attachment struct {
	Text      string       `json:"text"`
	Color     string       `json:"color"`
	Title     string       `json:"title"`
	TitleLink string       `json:"title_link"`
	Fields    []SlackField `json:"fields,omitempty"`
}

type SlackField struct {
	Title string `json:"title"`
	Value string `json:"value"`
	Short bool   `json:"short"`
}

func buildSlackMessage(msg *alertMsg) *SlackMessage {
	_, color := severityColor(msg)
	fields := []SlackField{{Title: "Chain", Value: msg.chainId, Short: true}}
	if !msg.resolved {
		fields = append(fields, SlackField{Title: "Severity", Value: msg.severity, Short: true})
	}
	return &SlackMessage{
		Text: strings.TrimSpace(msg.slkMentions),
		Attachments: []Attachment{
			{
				Title:  alertHeading(msg),
				Text:   slackTime(slackEsc.Replace(alertBody(msg))),
				Color:  color,
				Fields: fields,
			},
		},
	}
}

func notifyDiscord(msg *alertMsg) (err error) {
	if !msg.disc {
		return nil
	}
	if !shouldNotify(msg, di) {
		return nil
	}
	discPost := buildDiscordMessage(msg)
	data, err := json.MarshalIndent(discPost, "", "  ")
	if err != nil {
		l("⚠️ Could not notify discord!", err)
		return err
	}

	// a webhook takes five posts per two seconds; a burst of alerts (several proposals at once) runs into that,
	// so a 429 waits for the window Discord names and tries again rather than losing the message
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequest("POST", msg.discHook, bytes.NewBuffer(data))
		if err != nil {
			l("⚠️ Could not notify discord!", err)
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := notifyClient.Do(req)
		if err != nil {
			err = sendErr(err)
			l("⚠️ Could not notify discord!", err)
			return err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == 204:
			return nil
		case resp.StatusCode == 429:
			wait := 2 * time.Second
			if s, e := strconv.ParseFloat(resp.Header.Get("X-RateLimit-Reset-After"), 64); e == nil && s > 0 && s < 30 {
				wait = time.Duration(s*float64(time.Second)) + 250*time.Millisecond
			}
			l(fmt.Sprintf("⏳ discord rate limit, retrying in %.1fs", wait.Seconds()))
			time.Sleep(wait)
		default:
			l(fmt.Sprintf("⚠️ Could not notify discord! Returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			return fmt.Errorf("discord returned %d", resp.StatusCode)
		}
	}
	l("⚠️ Could not notify discord! Rate limited on every attempt")
	return errors.New("discord rate limited")
}

type DiscordMessage struct {
	Username  string         `json:"username,omitempty"`
	AvatarUrl string         `json:"avatar_url,omitempty"`
	Content   string         `json:"content"`
	Embeds    []DiscordEmbed `json:"embeds,omitempty"`
}

type DiscordEmbed struct {
	Title       string         `json:"title,omitempty"`
	Url         string         `json:"url,omitempty"`
	Description string         `json:"description"`
	Color       uint           `json:"color"`
	Fields      []DiscordField `json:"fields,omitempty"`
	Timestamp   string         `json:"timestamp,omitempty"`
}

type DiscordField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

// alertKind names the kind of alert from its text, so the chat channels can head it with an emoji and a title
// without changing the messages, which are also the de-duplication keys.
func alertKind(message string) (emoji, kind string) {
	switch {
	case strings.HasPrefix(message, "proposal ") || strings.HasPrefix(message, "upgrade proposal "):
		return "🗳️", "Governance"
	case strings.HasPrefix(message, "upgrade "):
		return "⬆️", "Upgrade"
	case strings.HasPrefix(message, "voting power"):
		return "📊", "Voting power"
	case strings.HasPrefix(message, "RPC node "):
		return "📡", "RPC node down"
	case strings.HasPrefix(message, "no RPC endpoints"):
		return "📡", "No RPC endpoints"
	case strings.HasPrefix(message, "stalled"):
		return "⏸️", "Chain stalled"
	case strings.Contains(message, "has missed"):
		return "❌", "Missed blocks"
	case strings.Contains(message, "no longer active"):
		return "⚠️", "Validator inactive"
	}
	return "🚨", "Alert"
}

// alertHeading is the one-line title for a chat message: the kind, the chain, and whether it is a resolve.
func alertHeading(msg *alertMsg) string {
	emoji, kind := alertKind(msg.message)
	if msg.resolved {
		return "✅ Resolved: " + kind + " on " + msg.chain
	}
	return emoji + " " + kind + " on " + msg.chain
}

// alertBody breaks the one-line message into readable lines and drops the chain id, which the heading carries.
func (m *alertMsg) shown() string {
	if m.text != "" {
		return m.text
	}
	return m.message
}

func alertBody(msg *alertMsg) string {
	body := strings.Replace(msg.shown(), " on "+msg.chainId, "", 1)
	for _, r := range []struct{ from, to string }{
		{" is open for voting until ", "\nopen for voting until "},
		{": proposal #", "\nproposal #"},
		{", voting ends ", "\nvoting ends "},
		{", planned for height ", "\nplanned for height "},
		{" closes in under ", "\ncloses in under "},
		{" and ", "\n"},
		{" has been down for ", "\ndown for "},
		{": have not seen", "\nhave not seen"},
	} {
		body = strings.Replace(body, r.from, r.to, 1)
	}
	return body
}

// severityColor is the embed colour for Discord and Slack.
func severityColor(msg *alertMsg) (discord uint, slack string) {
	switch {
	case msg.resolved:
		return 0x3CCF8E, "good"
	case msg.severity == "critical" || msg.severity == "error":
		return 0xE5534B, "danger"
	case msg.severity == "warning":
		return 0xF0A53A, "warning"
	}
	return 0x3B8BE0, "#3B8BE0"
}

// utcStamp matches the "2026-11-10 17:14 UTC" times the governance notices carry.
var utcStamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC`)

// stampTimes rewrites each UTC time in the body with mark, given the unix time and the original text. It runs after
// escaping, since the escape would neutralise the markup.
func stampTimes(body string, mark func(unix int64, utc string) string) string {
	return utcStamp.ReplaceAllStringFunc(body, func(s string) string {
		t, err := time.Parse("2006-01-02 15:04 UTC", s)
		if err != nil {
			return s
		}
		return mark(t.Unix(), s)
	})
}

// discordTime uses Discord's <t:unix:f> markup, rendered in the viewer's own time zone.
func discordTime(body string) string {
	return stampTimes(body, func(u int64, _ string) string { return fmt.Sprintf("<t:%d:f>", u) })
}

// slackTime uses Slack's date token, rendered in the viewer's time zone with the UTC text as the fallback.
func slackTime(body string) string {
	return stampTimes(body, func(u int64, utc string) string {
		return fmt.Sprintf("<!date^%d^{date_short_pretty} at {time}|%s>", u, utc)
	})
}

// telegramText is the HTML-mode message: bold heading, body, then chain and severity, which is as close as
// Telegram gets to the embeds; it has no viewer-local time markup, so times stay UTC.
func telegramText(msg *alertMsg) string {
	text := "<b>" + html.EscapeString(alertHeading(msg)) + "</b>\n" + html.EscapeString(alertBody(msg)) + "\n\nChain: " + html.EscapeString(msg.chainId)
	if !msg.resolved {
		text += "  Severity: " + msg.severity
	}
	if msg.tgMentions != "" {
		text += "\n" + msg.tgMentions
	}
	return text
}

func buildDiscordMessage(msg *alertMsg) *DiscordMessage {
	color, _ := severityColor(msg)
	fields := []DiscordField{{Name: "Chain", Value: msg.chainId, Inline: true}}
	if !msg.resolved {
		fields = append(fields, DiscordField{Name: "Severity", Value: msg.severity, Inline: true})
	}
	return &DiscordMessage{
		Username: "Tenderduty",
		Content:  msg.discMentions,
		Embeds: []DiscordEmbed{{
			Title:       alertHeading(msg),
			Description: discordTime(discordEsc.Replace(alertBody(msg))),
			Color:       color,
			Fields:      fields,
			Timestamp:   time.Now().UTC().Format(time.RFC3339),
		}},
	}
}

func notifyTg(msg *alertMsg) (err error) {
	if !msg.tg {
		return nil
	}
	if !shouldNotify(msg, tg) {
		return nil
	}
	bot, err := tgbotapi.NewBotAPIWithClient(msg.tgKey, tgbotapi.APIEndpoint, notifyClient)
	if err != nil {
		err = sendErr(err, msg.tgKey)
		l("notify telegram:", err)
		return
	}

	mc := tgbotapi.NewMessageToChannel(msg.tgChannel, telegramText(msg))
	mc.ParseMode = tgbotapi.ModeHTML
	_, err = bot.Send(mc)
	if err != nil {
		err = sendErr(err, msg.tgKey)
		l("telegram send:", err)
	}
	return err
}

func notifyPagerduty(msg *alertMsg) (err error) {
	if !msg.pd {
		return nil
	}
	if !shouldNotify(msg, pd) {
		return nil
	}
	// key from the example, don't spam their api
	if msg.key == "aaaaaaaaaaaabbbbbbbbbbbbbcccccccccccc" {
		l("invalid pagerduty key")
		return
	}
	action := "trigger"
	if msg.resolved {
		action = "resolve"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = pagerduty.ManageEventWithContext(ctx, pagerduty.V2Event{
		RoutingKey: msg.key,
		Action:     action,
		DedupKey:   msg.uniqueId,
		Payload: &pagerduty.V2Payload{
			Summary:  msg.shown(),
			Source:   msg.uniqueId,
			Severity: msg.severity,
		},
	})
	return
}

// listAlarms returns the active alarms for a chain, oldest first.
func listAlarms(chain string) []dash.AlertStatus {
	alarms.notifyMux.RLock()
	defer alarms.notifyMux.RUnlock()
	out := make([]dash.AlertStatus, 0, len(alarms.AllAlarms[chain]))
	for msg, a := range alarms.AllAlarms[chain] {
		out = append(out, dash.AlertStatus{Message: msg, Since: a.Since.Unix(), Severity: a.Severity})
	}
	// alarms that carry a deadline (governance notices) sort by it, soonest first, after the operational ones;
	// the rest by age, then text, so the list holds still between updates
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := deadline(out[i].Message), deadline(out[j].Message)
		if di != dj {
			return di < dj
		}
		if out[i].Since != out[j].Since {
			return out[i].Since < out[j].Since
		}
		return out[i].Message < out[j].Message
	})
	return out
}

var deadlineRex = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2} UTC`)

// deadline is the "YYYY-MM-DD HH:MM UTC" an alarm text names, or empty when it names none.
func deadline(msg string) string {
	return deadlineRex.FindString(msg)
}

// alert creates a universal alert and pushes it to the alertChan to be delivered to appropriate services
func (c *Config) alert(chainName, message, severity string, resolved bool, id *string) {
	c.alertText(chainName, message, "", severity, resolved, id)
}

// alertText is alert with a chat text of its own, so a resolve can say what happened instead of repeating the
// alert. The message stays the alarm key for dedup, the dashboard and the saved state.
func (c *Config) alertText(chainName, message, text, severity string, resolved bool, id *string) {
	c.chainsMux.RLock()
	uniq := c.Chains[chainName].ValAddress
	if id != nil {
		uniq = *id
	}
	if uniq == "" {
		uniq = c.Chains[chainName].ChainId
	}
	if resolved {
		// under the id the alarm was raised with, which the chain's settings may no longer give
		alarms.notifyMux.RLock()
		if was := alarms.AllAlarms[chainName][message].Id; was != "" {
			uniq = was
		}
		alarms.notifyMux.RUnlock()
	}
	al := c.Chains[chainName].Alerts
	a := &alertMsg{
		pd:           c.Pagerduty.Enabled && al.Pagerduty.Enabled && wants(al.Pagerduty.SeverityThreshold, severity, resolved),
		disc:         c.Discord.Enabled && al.Discord.Enabled && wants(al.Discord.SeverityThreshold, severity, resolved),
		tg:           c.Telegram.Enabled && al.Telegram.Enabled && wants(al.Telegram.SeverityThreshold, severity, resolved),
		slk:          c.Slack.Enabled && al.Slack.Enabled && wants(al.Slack.SeverityThreshold, severity, resolved),
		severity:     severity,
		resolved:     resolved,
		chain:        chainName,
		chainId:      c.Chains[chainName].ChainId,
		message:      message,
		text:         text,
		uniqueId:     uniq,
		key:          c.Chains[chainName].Alerts.Pagerduty.ApiKey,
		tgChannel:    c.Chains[chainName].Alerts.Telegram.Channel,
		tgKey:        c.Chains[chainName].Alerts.Telegram.ApiKey,
		tgMentions:   strings.Join(c.Chains[chainName].Alerts.Telegram.Mentions, " "),
		discHook:     c.Chains[chainName].Alerts.Discord.Webhook,
		discMentions: strings.Join(c.Chains[chainName].Alerts.Discord.Mentions, " "),
		slkHook:      c.Chains[chainName].Alerts.Slack.Webhook,
		slkMentions:  strings.Join(c.Chains[chainName].Alerts.Slack.Mentions, " "),
	}
	c.alertChan <- a
	c.chainsMux.RUnlock()
	alarms.notifyMux.Lock()
	defer alarms.notifyMux.Unlock()
	if alarms.AllAlarms[chainName] == nil {
		alarms.AllAlarms[chainName] = make(map[string]alarmInfo)
	}
	cur, open := alarms.AllAlarms[chainName][message]
	switch {
	case resolved && open:
		delete(alarms.AllAlarms[chainName], message)
	case resolved:
	case open:
		// raised again while still open: keep when it started, the severity may have been reconfigured
		alarms.AllAlarms[chainName][message] = alarmInfo{Since: cur.Since, Severity: severity, Id: uniq}
	default:
		alarms.AllAlarms[chainName][message] = alarmInfo{Since: time.Now(), Severity: severity, Id: uniq}
	}
}

// severityRank orders pagerduty severities so a channel threshold can be compared against an alert. Anything
// unrecognised ranks as critical so a typo never silences an alert.
func severityRank(s string) int {
	switch strings.ToLower(s) {
	case "info":
		return 0
	case "warning":
		return 1
	case "error":
		return 2
	}
	return 3
}

// wants reports whether a channel takes an alert of this severity. Resolves always go through, the dedup logic
// drops them when nothing was sent.
func wants(threshold, severity string, resolved bool) bool {
	return resolved || severityRank(severity) >= severityRank(threshold)
}

// alertEvent sends a one-off notice for something that already happened and has no resolved state, such as a
// change in voting power. It is not kept in the active alarm list.
func (c *Config) alertEvent(chainName, message, severity string, id *string) {
	c.alert(chainName, message, severity, false, id)
	alarms.forget(chainName, message)
}

// openAlarms lists the open alarms of one kind on a chain, for sweeping the ones restored from the state file that
// nothing running knows about any more.
func openAlarms(chain, kind string) []string {
	alarms.notifyMux.RLock()
	defer alarms.notifyMux.RUnlock()
	var out []string
	for msg := range alarms.AllAlarms[chain] {
		if _, k := alertKind(msg); k == kind {
			out = append(out, msg)
		}
	}
	return out
}

// forget drops alarms from the dashboard without sending a resolve.
func (a *alarmCache) forget(chain string, messages ...string) {
	a.notifyMux.Lock()
	defer a.notifyMux.Unlock()
	for _, m := range messages {
		delete(a.AllAlarms[chain], m)
	}
}

// restored goes through the alarms read from the state file, once, before any chain is watched. An alarm on a chain
// that is still configured is left to that chain's own checks. A chain that has left the configuration can resolve
// nothing, so its open alarms are returned as resolves for the top-level channels: its own webhooks and keys went
// with its config block. A sent entry with no open alarm behind it (a notice a later one took over from, a one-off
// event) is dropped.
func (a *alarmCache) restored(c *Config) []*alertMsg {
	a.notifyMux.Lock()
	defer a.notifyMux.Unlock()
	gone := make(map[string]*alertMsg)
	for chain, open := range a.AllAlarms {
		cc := c.Chains[chain]
		for message, info := range open {
			_, kind := alertKind(message)
			switch {
			case cc == nil:
				m := &alertMsg{
					resolved: true, severity: "info", chain: chain, chainId: chain, message: message,
					text:     chain + " was removed from the configuration, closing: " + message,
					uniqueId: info.Id, key: c.Pagerduty.ApiKey,
					discHook: c.Discord.Webhook, slkHook: c.Slack.Webhook, tgKey: c.Telegram.ApiKey, tgChannel: c.Telegram.Channel,
				}
				gone[dedupKey(m)] = m
			case kind == "Voting power" || kind == "Alert":
				delete(open, message) // a one-off event, no check resolves it
			default:
				l(fmt.Sprintf("📂 restored alarm on %s - %s", chain, message))
				// the count is not saved, so the alarm stands until the validator signs a block
				if kind == "Missed blocks" && !strings.Contains(message, missedPct) {
					cc.statConsecutiveMiss = float64(cc.Alerts.ConsecutiveMissed)
				}
			}
		}
		if cc == nil {
			delete(a.AllAlarms, chain)
		}
	}
	for _, d := range []struct {
		name string
		sent map[string]time.Time
		ok   bool // the top-level settings can reach the channel
		flag func(*alertMsg) *bool
	}{
		{"PagerDuty", a.SentPdAlarms, c.Pagerduty.Enabled && c.Pagerduty.ApiKey != "", func(m *alertMsg) *bool { return &m.pd }},
		{"Discord", a.SentDiAlarms, c.Discord.Enabled && c.Discord.Webhook != "", func(m *alertMsg) *bool { return &m.disc }},
		{"Telegram", a.SentTgAlarms, c.Telegram.Enabled && c.Telegram.ApiKey != "" && c.Telegram.Channel != "", func(m *alertMsg) *bool { return &m.tg }},
		{"Slack", a.SentSlkAlarms, c.Slack.Enabled && c.Slack.Webhook != "", func(m *alertMsg) *bool { return &m.slk }},
	} {
		for key := range d.sent {
			chain, message, _ := strings.Cut(key, "\x00")
			// PagerDuty resolves by id, which state files written before the id was kept do not have
			if m := gone[key]; m != nil && d.ok && (d.name != "PagerDuty" || m.uniqueId != "") {
				*d.flag(m) = true // the entry goes when the resolve is sent
				continue
			}
			if c.Chains[chain] == nil {
				l(fmt.Sprintf("🗑 %s is no longer configured, dropping its %s alarm; if it is still open there, close it by hand - %s", chain, d.name, message))
			} else if _, open := a.AllAlarms[chain][message]; open {
				continue
			}
			delete(d.sent, key)
		}
	}
	out := make([]*alertMsg, 0, len(gone))
	for _, m := range gone {
		l(fmt.Sprintf("🗑 %s is no longer configured, closing its alarm - %s", m.chain, m.message))
		out = append(out, m)
	}
	return out
}

// setAlarm raises the alarm when its condition holds and none is open, and resolves the open ones when it does not.
// The open alarms come from the shared list, which the state file restores, and each is resolved by the text it was
// raised with, so a restart, a renamed validator or a changed threshold cannot leave one that nothing resolves.
func (cc *ChainConfig) setAlarm(on bool, open []string, msg, severity string, id *string) {
	switch {
	case on && len(open) == 0:
		td.alert(cc.name, msg, severity, false, id)
	case !on:
		for _, m := range open {
			td.alert(cc.name, m, "info", true, id)
		}
	}
}

// missedPct is the part of the text that tells the slashing window alarm from the consecutive one; both are of
// the kind "Missed blocks".
const missedPct = "has missed > "

// watch handles monitoring for missed blocks, stalled chain, node downtime
// and also updates a few prometheus stats
func (cc *ChainConfig) watch() {
	noRpc := fmt.Sprintf("no RPC endpoints are working for %s", cc.ChainId)

	// wait until we have a moniker:
	noNodesSec := 0 // delay a no-nodes alarm for 30 seconds, too noisy.
	for {
		if cc.valInfo == nil || cc.valInfo.Moniker == "not connected" {
			time.Sleep(time.Second)
			if cc.Alerts.AlertIfNoServers && cc.noNodes && noNodesSec >= 60*td.NodeDownMin {
				cc.setAlarm(true, openAlarms(cc.name, "No RPC endpoints"), noRpc, "critical", cc.alertId(""))
			}
			noNodesSec += 1
			continue
		}
		noNodesSec = 0
		break
	}
	// initial stat creation for nodes, we only update again if the node is positive
	if td.Prom {
		for _, node := range cc.Nodes {
			td.statsChan <- cc.mkUpdate(metricNodeDownSeconds, 0, node.Url)
		}
	}

	for {
		time.Sleep(2 * time.Second)

		// alert if we can't monitor
		open := openAlarms(cc.name, "No RPC endpoints")
		switch {
		case cc.Alerts.AlertIfNoServers && cc.noNodes && len(open) == 0:
			noNodesSec += 2
			if noNodesSec <= 30*td.NodeDownMin {
				if noNodesSec%20 == 0 {
					l(fmt.Sprintf("no nodes available on %s for %d seconds, deferring alarm", cc.ChainId, noNodesSec))
				}
			} else {
				noNodesSec = 0
				td.alert(cc.name, noRpc, "critical", false, cc.alertId(""))
			}
		case !cc.Alerts.AlertIfNoServers || !cc.noNodes:
			noNodesSec = 0
			cc.setAlarm(false, open, "", "", cc.alertId(""))
		}

		cc.checkAlarms()

		if td.Prom {
			// raw block timer, ignoring finalized state
			td.statsChan <- cc.mkUpdate(metricLastBlockSecondsNotFinal, time.Since(cc.lastBlockTime).Seconds(), "")
			// update node-down times for prometheus
			for _, node := range cc.Nodes {
				if node.down && !node.downSince.IsZero() {
					td.statsChan <- cc.mkUpdate(metricNodeDownSeconds, time.Since(node.downSince).Seconds(), node.Url)
				}
			}
		}
	}
}

// checkAlarms holds the chain's state against its open alarms: stalled chain, inactive validator, missed blocks
// and nodes that are down.
func (cc *ChainConfig) checkAlarms() {
	// stalled chain detection. Until a block or a node's status has been seen nothing is known about the chain, and
	// an alarm restored from the state file stands.
	if !cc.lastBlockTime.IsZero() || !cc.Alerts.StalledAlerts {
		stalled := cc.Alerts.StalledAlerts && cc.lastBlockTime.Before(time.Now().Add(time.Duration(-cc.Alerts.Stalled)*time.Minute))
		msg := fmt.Sprintf("stalled: have not seen a new block on %s in %d minutes", cc.ChainId, cc.Alerts.Stalled)
		if cc.upgrade != nil && cc.upgrade.Height-cc.lastBlockNum <= 1 && cc.upgrade.Height >= cc.lastBlockNum {
			msg += fmt.Sprintf(", the chain halted at upgrade height %d (%s) and needs the new binary", cc.upgrade.Height, cc.upgrade.Name)
		}
		cc.setAlarm(stalled, openAlarms(cc.name, "Chain stalled"), msg, cc.Alerts.StalledPriority, cc.alertId(""))
	}

	// the validator checks do not apply to a chain watched without one, where they only resolve what is left open
	validator := !cc.rpcOnly()

	// jailed detection: raised when the validator leaves the active set, resolved once it is bonded again. A failed
	// query reads as unbonded with no moniker, which the moniker comparison keeps from raising it.
	inactive := openAlarms(cc.name, "Validator inactive")
	switch {
	case !validator || !cc.Alerts.AlertIfInactive || cc.valInfo.Bonded:
		cc.setAlarm(false, inactive, "", "", cc.alertId("jailed"))
	case cc.lastValInfo != nil && cc.lastValInfo.Bonded && cc.lastValInfo.Moniker == cc.valInfo.Moniker:
		state := "jailed"
		if cc.valInfo.Tombstoned {
			state = "☠️ tombstoned 🪦"
		}
		cc.setAlarm(true, inactive, fmt.Sprintf("%s is no longer active on %s: validator is %s", cc.valInfo.Moniker, cc.ChainId, state),
			"critical", cc.alertId("jailed"))
	}

	// consecutive missed blocks, and the share of the slashing window missed
	var consecutive, percent []string
	for _, m := range openAlarms(cc.name, "Missed blocks") {
		if strings.Contains(m, missedPct) {
			percent = append(percent, m)
		} else {
			consecutive = append(consecutive, m)
		}
	}
	cc.setAlarm(validator && cc.Alerts.ConsecutiveAlerts && int(cc.statConsecutiveMiss) >= cc.Alerts.ConsecutiveMissed, consecutive,
		fmt.Sprintf("%s has missed %d blocks on %s", cc.valInfo.Moniker, cc.Alerts.ConsecutiveMissed, cc.ChainId),
		cc.Alerts.ConsecutivePriority, cc.alertId("consecutive"))
	// the window is not known until the first signing info answer, and until then a restored alarm stands
	if pct := validator && cc.Alerts.PercentageAlerts; !pct || cc.valInfo.Window > 0 {
		cc.setAlarm(pct && 100*float64(cc.valInfo.Missed)/float64(cc.valInfo.Window) > float64(cc.Alerts.Window), percent,
			fmt.Sprintf("%s %s%d%% of the slashing window's blocks on %s", cc.valInfo.Moniker, missedPct, cc.Alerts.Window, cc.ChainId),
			cc.Alerts.PercentagePriority, cc.alertId("percent"))
	}

	// node down alarms, by url
	down := make(map[string][]string)
	for _, m := range openAlarms(cc.name, "RPC node down") {
		u, _, _ := strings.Cut(strings.TrimPrefix(m, "RPC node "), " ")
		down[u] = append(down[u], m)
	}
	for _, node := range cc.Nodes {
		cc.setAlarm(node.AlertIfDown && node.down && !node.downSince.IsZero() && time.Since(node.downSince) > time.Duration(td.NodeDownMin)*time.Minute,
			down[node.Url], fmt.Sprintf("RPC node %s has been down for > %d minutes on %s", node.Url, td.NodeDownMin, cc.ChainId),
			td.NodeDownSeverity, &node.Url)
	}
	for u, open := range down {
		// a node that has left the configuration
		if !slices.ContainsFunc(cc.Nodes, func(n *NodeConfig) bool { return n.Url == u }) {
			cc.setAlarm(false, open, "", "", &u)
		}
	}
}
