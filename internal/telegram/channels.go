package telegram

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Dialog listing bounds: pages of 100 (Telegram's maximum), and at most
// maxDialogs dialogs per listing, so one API call stays short and passive
// under the metadata rate limit.
const (
	dialogsPageSize = 100
	maxDialogs      = 1000
)

// usernameNotFoundErrors mean no peer has the username.
var usernameNotFoundErrors = []string{"USERNAME_NOT_OCCUPIED", "USERNAME_INVALID"}

// classHistoryRequest is the class of a history request the adapter
// refuses (page size or message ID out of range): permanent.
const classHistoryRequest = "history_request_invalid"

// errStoreHash wraps a failure to store an access hash.
var errStoreHash = errors.New("storing a channel access hash")

// errNoAccessHashStore is returned when the client was built without an
// access hash store.
var errNoAccessHashStore = errors.New("telegram: no channel access hash store configured")

// channelOps lists, resolves and reads channels through the rate-limited
// metadata client. It never joins a channel. Every channel access hash it
// sees is stored for the account.
type channelOps struct {
	meta   *tg.Client
	hashes service.ChannelAccessHashStore
}

var _ service.TelegramChannels = (*channelOps)(nil)

func newChannelOps(meta tg.Invoker, hashes service.ChannelAccessHashStore) *channelOps {
	return &channelOps{meta: tg.NewClient(meta), hashes: hashes}
}

// ListChannels implements service.TelegramChannels with messages.getDialogs,
// paginated by gotd's dialog iterator.
func (c *channelOps) ListChannels(ctx context.Context, userID int64) (service.DialogList, error) {
	if c.hashes == nil {
		return service.DialogList{}, errNoAccessHashStore
	}
	var out service.DialogList
	err := c.walkDialogs(ctx, userID, func(ch service.TelegramChannel) bool {
		out.Channels = append(out.Channels, ch)
		return true
	}, &out.Truncated)
	if err != nil {
		return service.DialogList{}, err
	}
	return out, nil
}

// errStopWalk ends a dialog walk early.
var errStopWalk = errors.New("stop walking dialogs")

// walkDialogs calls fn for each channel among the first maxDialogs
// dialogs of the main list and then the archive (folder 1), until fn
// returns false. truncated is set when more dialogs remain. gotd's
// ForEachFolder sends folder_id on every request and skips the folder
// entries themselves.
func (c *channelOps) walkDialogs(ctx context.Context, userID int64, fn func(service.TelegramChannel) bool, truncated *bool) error {
	seen := 0
	err := dialogs.NewQueryBuilder(c.meta).ForEachFolder(ctx, dialogsPageSize, func(ctx context.Context, _ int, elem dialogs.Elem) error {
		if seen == maxDialogs {
			if truncated != nil {
				*truncated = true
			}
			return errStopWalk
		}
		seen++
		d, ok := elem.Dialog.(*tg.Dialog)
		if !ok {
			return nil
		}
		p, ok := d.Peer.(*tg.PeerChannel)
		if !ok {
			return nil
		}
		ch, ok := elem.Entities.Channel(p.ChannelID)
		if !ok {
			return nil
		}
		info, err := c.remember(ctx, userID, ch)
		if err != nil {
			return err
		}
		if !fn(info) {
			return errStopWalk
		}
		return nil
	}, dialogFolders...)
	switch {
	case err == nil, errors.Is(err, errStopWalk):
		return nil
	case errors.Is(err, errStoreHash):
		return err
	default:
		return mapError("listing dialogs", err)
	}
}

// dialogFolders are the main dialog list and the archive.
var dialogFolders = []int{0, 1}

// findInDialogs looks for channelID in the dialogs, storing the access
// hashes it sees. A channel that is not there, or was left, is
// ErrChannelNotJoined.
func (c *channelOps) findInDialogs(ctx context.Context, userID, channelID int64) (service.TelegramChannel, error) {
	var (
		match   service.TelegramChannel
		matched bool
	)
	err := c.walkDialogs(ctx, userID, func(ch service.TelegramChannel) bool {
		if ch.ID == channelID {
			match, matched = ch, true
			return false
		}
		return true
	}, nil)
	switch {
	case err != nil:
		return service.TelegramChannel{}, err
	case !matched, match.Left:
		return service.TelegramChannel{}, fmt.Errorf("resolving a channel: %w", service.ErrChannelNotJoined)
	}
	return match, nil
}

// ResolveUsername implements service.TelegramChannels with
// contacts.resolveUsername.
func (c *channelOps) ResolveUsername(ctx context.Context, userID int64, username string) (service.TelegramChannel, error) {
	if c.hashes == nil {
		return service.TelegramChannel{}, errNoAccessHashStore
	}
	res, err := c.meta.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
	if err != nil {
		if tgerr.Is(err, usernameNotFoundErrors...) {
			return service.TelegramChannel{}, fmt.Errorf("resolving a username: %w", service.ErrTelegramChannelNotFound)
		}
		return service.TelegramChannel{}, mapError("resolving a username", err)
	}
	p, ok := res.Peer.(*tg.PeerChannel)
	if !ok {
		return service.TelegramChannel{}, fmt.Errorf("resolving a username: %w", service.ErrNotAChannel)
	}
	info, err := c.member(ctx, userID, p.ChannelID, res.Chats)
	if err != nil {
		return service.TelegramChannel{}, err
	}
	// A min constructor carries no usable access hash. Without one stored,
	// the channel could not be read later: find it in the dialogs, which
	// carry the full constructor.
	_, found, err := c.hashes.GetChannelAccessHash(ctx, userID, p.ChannelID)
	if err != nil {
		return service.TelegramChannel{}, fmt.Errorf("resolving a username: %w", service.WithClass(service.ClassDB, err))
	}
	if !found {
		return c.findInDialogs(ctx, userID, p.ChannelID)
	}
	return info, nil
}

// ResolveChannelID implements service.TelegramChannels: channels.getChannels
// with the stored access hash, else a search of the dialogs.
func (c *channelOps) ResolveChannelID(ctx context.Context, userID, channelID int64) (service.TelegramChannel, error) {
	if c.hashes == nil {
		return service.TelegramChannel{}, errNoAccessHashStore
	}
	hash, found, err := c.hashes.GetChannelAccessHash(ctx, userID, channelID)
	if err != nil {
		return service.TelegramChannel{}, fmt.Errorf("resolving a channel: %w", service.WithClass(service.ClassDB, err))
	}
	if found {
		res, err := c.meta.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: channelID, AccessHash: hash}})
		switch {
		case err == nil:
			return c.member(ctx, userID, channelID, res.GetChats())
		case tgerr.Is(err, "CHANNEL_INVALID"):
			// A stale access hash: look for the channel in the dialogs.
		case tgerr.Is(err, notReadableErrors...):
			return service.TelegramChannel{}, fmt.Errorf("resolving a channel: %w: %w", service.ErrChannelNotReadable, sanitize(err))
		default:
			return service.TelegramChannel{}, mapError("resolving a channel", err)
		}
	}
	return c.findInDialogs(ctx, userID, channelID)
}

// member finds channelID in chats, stores its access hash and requires
// the account to be a member.
func (c *channelOps) member(ctx context.Context, userID, channelID int64, chats []tg.ChatClass) (service.TelegramChannel, error) {
	for _, chat := range chats {
		switch chat := chat.(type) {
		case *tg.Channel:
			if chat.ID != channelID {
				continue
			}
			info, err := c.remember(ctx, userID, chat)
			if err != nil {
				return service.TelegramChannel{}, err
			}
			if info.Left {
				return service.TelegramChannel{}, fmt.Errorf("resolving a channel: %w", service.ErrChannelNotJoined)
			}
			return info, nil
		case *tg.ChannelForbidden:
			if chat.ID == channelID {
				return service.TelegramChannel{}, fmt.Errorf("resolving a channel: %w", service.ErrChannelNotReadable)
			}
		case *tg.Chat, *tg.ChatForbidden:
			if chat.GetID() == channelID {
				return service.TelegramChannel{}, fmt.Errorf("resolving a channel: %w", service.ErrNotAChannel)
			}
		}
	}
	return service.TelegramChannel{}, errors.New("resolving a channel: the response does not include the channel")
}

// remember stores the channel's access hash, unless it is a min
// constructor (whose hash is not usable), and maps the channel.
func (c *channelOps) remember(ctx context.Context, userID int64, ch *tg.Channel) (service.TelegramChannel, error) {
	if hash, ok := ch.GetAccessHash(); ok && !ch.Min {
		if err := c.hashes.SetChannelAccessHash(ctx, userID, ch.ID, hash); err != nil {
			return service.TelegramChannel{}, fmt.Errorf("%w: %w", errStoreHash, service.WithClass(service.ClassDB, err))
		}
	}
	return channelInfo(ch), nil
}

func channelInfo(ch *tg.Channel) service.TelegramChannel {
	kind := service.ChannelSupergroup
	if ch.Broadcast {
		kind = service.ChannelBroadcast
	}
	username := ch.Username
	if username == "" {
		for _, u := range ch.Usernames {
			if u.Active {
				username = u.Username
				break
			}
		}
	}
	return service.TelegramChannel{
		ID: ch.ID, Title: ch.Title, Username: username, Kind: kind,
		Protected: ch.Noforwards, Left: ch.Left,
	}
}

// History implements service.TelegramChannels with messages.getHistory:
// one page, newest first. Messages outside (MinID, OffsetID) are dropped,
// as are empty (deleted) ones; LowestID still reports the lowest ID the
// response held, so the walk moves past a page of deleted messages. The
// channel's protection comes from the response; a response without the
// channel is an error. A stale access hash (CHANNEL_INVALID) is refreshed
// once from the dialogs and the request retried; if that does not help
// the channel is not readable.
func (c *channelOps) History(ctx context.Context, req service.HistoryRequest) (service.HistoryPage, error) {
	switch {
	case req.Limit < 1 || req.Limit > service.MaxHistoryPageSize:
		return service.HistoryPage{}, service.WithClass(classHistoryRequest,
			fmt.Errorf("reading history: %w: page size must be between 1 and %d", service.ErrInvalidArgument, service.MaxHistoryPageSize))
	case req.OffsetID < 0 || req.OffsetID > math.MaxInt32 || req.MinID < 0 || req.MinID > math.MaxInt32:
		return service.HistoryPage{}, service.WithClass(classHistoryRequest,
			fmt.Errorf("reading history: %w: message ID out of range", service.ErrInvalidArgument))
	}
	res, err := c.getHistory(ctx, req)
	if tgerr.Is(err, "CHANNEL_INVALID") && req.UserID != 0 && c.hashes != nil {
		hash, refreshed, rerr := c.refreshHash(ctx, req.UserID, req.ChannelID, req.AccessHash)
		switch {
		case rerr != nil && !errors.Is(rerr, service.ErrChannelNotJoined):
			return service.HistoryPage{}, rerr
		case refreshed:
			req.AccessHash = hash
			res, err = c.getHistory(ctx, req)
		}
	}
	if err != nil {
		if tgerr.Is(err, notReadableErrors...) {
			return service.HistoryPage{}, fmt.Errorf("reading history: %w: %w", service.ErrChannelNotReadable, sanitize(err))
		}
		return service.HistoryPage{}, mapError("reading history", err)
	}
	mod, ok := res.AsModified()
	if !ok {
		return service.HistoryPage{}, fmt.Errorf("reading history: unexpected response %T", res)
	}
	return historyPage(req, mod)
}

func (c *channelOps) getHistory(ctx context.Context, req service.HistoryRequest) (tg.MessagesMessagesClass, error) {
	return c.meta.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
		Peer:     &tg.InputPeerChannel{ChannelID: req.ChannelID, AccessHash: req.AccessHash},
		OffsetID: int(req.OffsetID),
		MinID:    int(req.MinID),
		Limit:    req.Limit,
	})
}

// refreshHash looks for the channel in the dialogs, which stores its
// current access hash, and reports whether that hash differs from stale.
func (c *channelOps) refreshHash(ctx context.Context, userID, channelID, stale int64) (int64, bool, error) {
	if _, err := c.findInDialogs(ctx, userID, channelID); err != nil {
		return 0, false, err
	}
	hash, found, err := c.hashes.GetChannelAccessHash(ctx, userID, channelID)
	if err != nil {
		return 0, false, fmt.Errorf("reading history: %w", service.WithClass(service.ClassDB, err))
	}
	return hash, found && hash != stale, nil
}

// historyPage maps a history response.
func historyPage(req service.HistoryRequest, mod tg.ModifiedMessagesMessages) (service.HistoryPage, error) {
	var channel *tg.Channel
	for _, chat := range mod.GetChats() {
		switch chat := chat.(type) {
		case *tg.Channel:
			if chat.ID == req.ChannelID {
				channel = chat
			}
		case *tg.ChannelForbidden:
			if chat.ID == req.ChannelID {
				return service.HistoryPage{}, fmt.Errorf("reading history: %w", service.ErrChannelNotReadable)
			}
		}
	}
	msgs := mod.GetMessages()
	if channel == nil {
		if len(msgs) == 0 {
			// The end of the history: nothing to protect.
			return service.HistoryPage{}, nil
		}
		return service.HistoryPage{}, errors.New("reading history: the response does not include the channel")
	}

	page := service.HistoryPage{ChannelProtected: channel.Noforwards}
	for _, m := range msgs {
		id := int64(m.GetID())
		if id > 0 && (page.LowestID == 0 || id < page.LowestID) {
			page.LowestID = id
		}
		if id <= req.MinID || (req.OffsetID > 0 && id >= req.OffsetID) {
			continue
		}
		switch m := m.(type) {
		case *tg.Message:
			page.Messages = append(page.Messages, service.HistoryMessage{
				ID: id, Date: unixTime(m.Date), Noforwards: m.Noforwards, Document: historyDocument(m.Media),
			})
		case *tg.MessageService:
			page.Messages = append(page.Messages, service.HistoryMessage{ID: id, Date: unixTime(m.Date)})
		}
	}
	return page, nil
}

func historyDocument(media tg.MessageMediaClass) *service.HistoryDocument {
	md, ok := media.(*tg.MessageMediaDocument)
	if !ok {
		return nil
	}
	doc, ok := md.Document.(*tg.Document)
	if !ok {
		return nil
	}
	out := &service.HistoryDocument{ID: doc.ID, MimeType: doc.MimeType, Size: doc.Size}
	for _, a := range doc.Attributes {
		if fn, ok := a.(*tg.DocumentAttributeFilename); ok {
			out.FileName = fn.FileName
			break
		}
	}
	return out
}

func unixTime(sec int) time.Time { return time.Unix(int64(sec), 0).UTC() }
