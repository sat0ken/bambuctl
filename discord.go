//go:build serve

package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/sat0ken/bambuctl/internal/store"
)

// event is something serve tells people about.
type event struct {
	Kind      string // one of the ev* constants
	App       store.App
	Jobs      []store.Job // evQueued, evHeld
	Job       store.Job   // evStarted, evFinished, evFailed
	Took      time.Duration
	Confirm   bool       // evFinished in confirm mode: the plate must be cleared
	PlateSeq  int64      // the plate wait, for the button
	Next      *store.Job // the next job waiting, if any
	NextCount int        // how many jobs wait in all
	Reason    string     // evFailed, evAppError
	Paused    bool       // evFailed: the queue was paused
}

const (
	evQueued   = "queued"
	evHeld     = "held"
	evStarted  = "started"
	evFinished = "finished"
	evWaiting  = "waiting" // confirm mode: a job arrived while the plate waits
	evFailed   = "failed"
	evAppError = "app_error"
)

// notifier tells people about events. It must not block for long and its
// failures never stop printing.
type notifier interface {
	notify(ctx context.Context, ev event)
}

// logNotifier only logs: serve without a Discord bot.
type logNotifier struct{ log *slog.Logger }

func (n logNotifier) notify(_ context.Context, ev event) { logEvent(n.log, ev) }

func logEvent(log *slog.Logger, ev event) {
	switch ev.Kind {
	case evQueued, evHeld:
		for _, j := range ev.Jobs {
			log.Info("待ち行列に入れました", "event", ev.Kind, "job", j.ID, "file", j.Path, "plate", j.Plate, "commit", short(j.CommitSHA))
		}
	case evAppError:
		log.Warn("アプリのエラー", "app", ev.App.Name, "err", ev.Reason)
	case evFailed:
		log.Warn("ジョブが失敗しました", "job", ev.Job.ID, "file", ev.Job.Path, "err", ev.Reason, "paused", ev.Paused)
	default:
		log.Info("出来事", "event", ev.Kind, "job", ev.Job.ID, "file", ev.Job.Path)
	}
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// discordAPI is the part of discordgo.Session the bot uses, so tests can
// record what it sends.
type discordAPI interface {
	ChannelMessageSendComplex(channelID string, data *discordgo.MessageSend, options ...discordgo.RequestOption) (*discordgo.Message, error)
	ChannelMessageEditComplex(m *discordgo.MessageEdit, options ...discordgo.RequestOption) (*discordgo.Message, error)
	InteractionRespond(interaction *discordgo.Interaction, resp *discordgo.InteractionResponse, options ...discordgo.RequestOption) error
}

// Kinds of messages with buttons, kept in discord_messages.
const (
	msgPlate   = "plate"   // the plate is cleared: start the next job
	msgResume  = "resume"  // cleaned up after a failure: resume the queue
	msgPause   = "pause"   // pause the queue
	msgRelease = "release" // queue the held jobs
)

// discordBot sends events to a channel and takes button presses.
type discordBot struct {
	api       discordAPI
	channelID string
	allowed   map[string]bool // users who may press buttons; none: no buttons
	mention   string
	baseURL   string
	srv       *server
	log       *slog.Logger
}

func newDiscordBot(api discordAPI, c discordConfig, baseURL string, srv *server, log *slog.Logger) *discordBot {
	b := &discordBot{api: api, channelID: c.ChannelID, allowed: map[string]bool{}, mention: c.Mention, baseURL: strings.TrimRight(baseURL, "/"), srv: srv, log: log}
	for _, id := range c.AllowedUserIDs {
		b.allowed[id] = true
	}
	return b
}

func (b *discordBot) buttons() bool { return len(b.allowed) > 0 }

// Colours of the embeds.
const (
	colorInfo = 0x3b82f6
	colorOK   = 0x22c55e
	colorWarn = 0xf59e0b
	colorFail = 0xef4444
)

func (b *discordBot) notify(ctx context.Context, ev event) {
	logEvent(b.log, ev)
	msg, kind := b.render(ctx, ev)
	if msg == nil {
		return
	}
	if !b.buttons() {
		msg.Components = nil
		kind = ""
	}
	sent, err := b.api.ChannelMessageSendComplex(b.channelID, msg, discordgo.WithContext(ctx))
	if err != nil {
		b.log.Warn("Discord に送れませんでした", "event", ev.Kind, "err", err)
		return
	}
	if kind == "" {
		return
	}
	m := store.Message{ChannelID: sent.ChannelID, MessageID: sent.ID, Kind: kind, Printer: ev.Job.Printer, JobID: ev.Job.ID, AppID: ev.App.ID, PlateSeq: ev.PlateSeq}
	if sent.ChannelID == "" {
		m.ChannelID = b.channelID
	}
	if kind == msgRelease {
		m.Printer = ev.App.Printer
	}
	if ev.Next != nil && m.Printer == "" {
		m.Printer = ev.Next.Printer
	}
	if err := b.srv.st.AddMessage(ctx, m); err != nil {
		b.log.Warn("Discord のメッセージを記録できません", "err", err)
	}
}

func button(label string, style discordgo.ButtonStyle, id string) discordgo.MessageComponent {
	return discordgo.Button{Label: label, Style: style, CustomID: id}
}

func row(bs ...discordgo.MessageComponent) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: bs}}
}

func pauseButton(printer string) discordgo.MessageComponent {
	return button("待ち行列を一時停止", discordgo.SecondaryButton, "bambuctl:pause:"+printer)
}

func plateButton(printer string, seq int64) discordgo.MessageComponent {
	return button("プレートを空けた・次を印刷", discordgo.SuccessButton, fmt.Sprintf("bambuctl:plate:%s:%d", printer, seq))
}

func jobLine(j store.Job) string {
	s := fmt.Sprintf("`%s`", j.Path)
	if j.Plate != 1 || !shapeOnly(j.Path) {
		s += fmt.Sprintf(" プレート%d", j.Plate)
	}
	return s
}

func (b *discordBot) commitLink(j store.Job) string {
	sha := short(j.CommitSHA)
	if web := strings.TrimSuffix(j.RepoURL, ".git"); strings.HasPrefix(web, "https://") {
		sha = fmt.Sprintf("[%s](%s/commit/%s)", sha, web, j.CommitSHA)
	}
	s := sha
	if j.CommitMessage != "" {
		s += "「" + truncate(j.CommitMessage, 80) + "」"
	}
	if j.CommitAuthor != "" {
		s += " " + j.CommitAuthor
	}
	return s
}

func (b *discordBot) nextLine(ev event) string {
	if ev.Next == nil {
		return "待っているジョブはありません。"
	}
	s := fmt.Sprintf("次: %s(コミット %s)", jobLine(*ev.Next), b.commitLink(*ev.Next))
	if ev.NextCount > 1 {
		s += fmt.Sprintf(" ほか %d 件", ev.NextCount-1)
	}
	return s
}

// render builds the message for an event and the kind of its buttons.
func (b *discordBot) render(ctx context.Context, ev event) (*discordgo.MessageSend, string) {
	e := &discordgo.MessageEmbed{}
	msg := &discordgo.MessageSend{Embeds: []*discordgo.MessageEmbed{e}}
	kind := ""
	switch ev.Kind {
	case evQueued:
		if len(ev.Jobs) == 0 {
			return nil, ""
		}
		e.Color = colorInfo
		e.Title = fmt.Sprintf("📥 待ち行列に入れました(%s、%d 件)", ev.App.Name, len(ev.Jobs))
		var lines []string
		for _, j := range ev.Jobs {
			pos := b.srv.queuePosition(ctx, j)
			lines = append(lines, fmt.Sprintf("%s — %d 件目", jobLine(j), pos))
		}
		e.Description = strings.Join(lines, "\n") + "\n\nコミット " + b.commitLink(ev.Jobs[0])
		if ev.Confirm && ev.Next != nil {
			e.Description += "\n\nプレートを空けたら押してください。\n" + b.nextLine(ev)
			msg.Components = row(plateButton(ev.Next.Printer, ev.PlateSeq))
			kind = msgPlate
		}
	case evHeld:
		e.Color = colorWarn
		e.Title = fmt.Sprintf("⏸️ 変更が多いので保留にしました(%s、%d 件)", ev.App.Name, len(ev.Jobs))
		var lines []string
		for i, j := range ev.Jobs {
			if i == 10 {
				lines = append(lines, fmt.Sprintf("ほか %d 件", len(ev.Jobs)-10))
				break
			}
			lines = append(lines, jobLine(j))
		}
		e.Description = strings.Join(lines, "\n") + "\n\nよければ「保留を解除」で待ち行列に入れます。"
		if b.baseURL != "" {
			e.URL = b.baseURL + fmt.Sprintf("/apps/%d", ev.App.ID)
		}
		msg.Components = row(button("保留を解除", discordgo.PrimaryButton, fmt.Sprintf("bambuctl:release:%d", ev.App.ID)))
		kind = msgRelease
	case evStarted:
		e.Color = colorInfo
		e.Title = "🖨️ 印刷を始めました: " + ev.Job.Path
		e.Description = fmt.Sprintf("%s(%s)\nコミット %s", jobLine(ev.Job), ev.Job.AppName, b.commitLink(ev.Job))
		msg.Components = row(pauseButton(ev.Job.Printer))
		kind = msgPause
	case evFinished:
		e.Color = colorOK
		e.Title = fmt.Sprintf("✅ 印刷完了: %s(%s)", ev.Job.Path, formatDuration(ev.Took))
		if ev.Confirm {
			e.Description = "プレートを空けてください。\n" + b.nextLine(ev)
			if ev.Next != nil {
				msg.Components = row(plateButton(ev.Job.Printer, ev.PlateSeq), pauseButton(ev.Job.Printer))
				kind = msgPlate
			}
		} else {
			e.Description = b.nextLine(ev)
			if ev.Next != nil {
				msg.Components = row(pauseButton(ev.Job.Printer))
				kind = msgPause
			}
		}
	case evWaiting:
		if ev.Next == nil {
			return nil, ""
		}
		e.Color = colorWarn
		e.Title = "🔔 次の印刷を待っています"
		e.Description = "プレートを空けたら押してください。\n" + b.nextLine(ev)
		msg.Components = row(plateButton(ev.Next.Printer, ev.PlateSeq))
		kind = msgPlate
	case evFailed:
		e.Color = colorFail
		e.Title = "❌ 失敗しました: " + ev.Job.Path
		e.Description = ev.Reason
		if ev.Paused {
			e.Description += "\n\n待ち行列を一時停止しました。プレートを片付けてから再開してください。"
			msg.Components = row(button("片付けた・再開", discordgo.DangerButton, fmt.Sprintf("bambuctl:resume:%s:%d", ev.Job.Printer, ev.Job.ID)))
			kind = msgResume
		}
		if b.mention != "" {
			msg.Content = b.mention
		}
	case evAppError:
		e.Color = colorFail
		e.Title = "⚠️ アプリのエラー: " + ev.App.Name
		e.Description = ev.Reason
	default:
		return nil, ""
	}
	if b.baseURL != "" && e.URL == "" && ev.Job.ID != 0 {
		e.URL = fmt.Sprintf("%s/jobs/%d", b.baseURL, ev.Job.ID)
	}
	return msg, kind
}

func formatDuration(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 1 {
		return fmt.Sprintf("%d秒", int(d.Seconds()))
	}
	return formatMinutes(m)
}

// onInteraction handles a button press from the gateway.
func (b *discordBot) onInteraction(ctx context.Context, i *discordgo.Interaction) {
	if i.Type != discordgo.InteractionMessageComponent {
		return
	}
	id := i.MessageComponentData().CustomID
	parts := strings.Split(id, ":")
	if len(parts) < 3 || parts[0] != "bambuctl" {
		return
	}
	user := i.User
	if i.Member != nil && i.Member.User != nil {
		user = i.Member.User
	}
	if user == nil {
		return
	}
	if !b.allowed[user.ID] {
		b.log.Warn("許可されていない人がボタンを押しました", "user", user.ID, "name", user.Username, "button", id)
		b.ephemeral(ctx, i, "この操作はできません。")
		return
	}
	who := user.GlobalName
	if who == "" {
		who = user.Username
	}
	// This message's buttons go now, so the action does not edit it while
	// the answer below does.
	if i.Message != nil {
		b.srv.st.MessageUsed(ctx, i.ChannelID, i.Message.ID)
	}
	res, err := b.act(ctx, parts, who)
	if err != nil {
		b.log.Error("ボタンの操作に失敗しました", "button", id, "err", err)
		b.ephemeral(ctx, i, "操作に失敗しました: "+err.Error())
		return
	}
	if !res.done {
		b.ephemeral(ctx, i, res.text)
		b.removeButtons(ctx, i.ChannelID, i.Message)
		return
	}
	b.log.Info("ボタンで操作しました", "user", who, "button", id, "result", res.text)
	// Show on the message who pressed and what happens, without buttons.
	var embeds []*discordgo.MessageEmbed
	if i.Message != nil {
		embeds = i.Message.Embeds
	}
	content := fmt.Sprintf("**%s** が確認 → %s", who, res.text)
	if i.Message != nil && i.Message.Content != "" {
		content = i.Message.Content + "\n" + content
	}
	err = b.api.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{Content: content, Embeds: embeds, Components: []discordgo.MessageComponent{}},
	}, discordgo.WithContext(ctx))
	if err != nil {
		b.log.Warn("Discord に応答できませんでした", "err", err)
	}
}

// act carries out a button's action.
func (b *discordBot) act(ctx context.Context, parts []string, who string) (actionResult, error) {
	printer := parts[2]
	num := func(i int) int64 {
		if len(parts) <= i {
			return -1
		}
		n, err := strconv.ParseInt(parts[i], 10, 64)
		if err != nil {
			return -1
		}
		return n
	}
	switch parts[1] {
	case msgPlate:
		return b.srv.clearPlate(ctx, printer, num(3), who)
	case msgResume:
		return b.srv.resumeQueue(ctx, printer, who)
	case msgPause:
		return b.srv.pauseQueue(ctx, printer, who)
	case msgRelease:
		return b.srv.releaseHeld(ctx, num(2), who)
	}
	return actionResult{text: "知らないボタンです。"}, nil
}

func (b *discordBot) ephemeral(ctx context.Context, i *discordgo.Interaction, text string) {
	err := b.api.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Content: text, Flags: discordgo.MessageFlagsEphemeral},
	}, discordgo.WithContext(ctx))
	if err != nil {
		b.log.Warn("Discord に応答できませんでした", "err", err)
	}
}

func (b *discordBot) removeButtons(ctx context.Context, channelID string, m *discordgo.Message) {
	if m == nil {
		return
	}
	edit := discordgo.NewMessageEdit(channelID, m.ID)
	edit.Components = &[]discordgo.MessageComponent{}
	if _, err := b.api.ChannelMessageEditComplex(edit, discordgo.WithContext(ctx)); err != nil {
		b.log.Warn("Discord のボタンを消せませんでした", "err", err)
	}
	b.srv.st.MessageUsed(ctx, channelID, m.ID)
}

// closeButtons takes the buttons off the messages of a kind once what
// they ask for has been done another way (the screen, another message).
func (b *discordBot) closeButtons(ctx context.Context, kind, printer string) {
	ms, err := b.srv.st.OpenMessages(ctx, kind, printer)
	if err != nil {
		return
	}
	for _, m := range ms {
		b.removeButtons(ctx, m.ChannelID, &discordgo.Message{ID: m.MessageID})
	}
}
