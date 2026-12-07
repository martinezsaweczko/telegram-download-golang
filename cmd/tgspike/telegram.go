package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/query/messages"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/time/rate"
)

const (
	// Conservative rate for metadata requests: one per 500ms, burst 3.
	rateEvery = 500 * time.Millisecond
	rateBurst = 3
	// searchBatch is the page size of messages.search.
	searchBatch = 50
	// maxScanned bounds the documents scanned while filtering by MIME type,
	// so a channel without matches is not paged through entirely.
	maxScanned = 1000
	// outDirMode is the mode of a newly created download directory.
	outDirMode fs.FileMode = 0o750
	// downloadFileMode is the mode of downloaded files.
	downloadFileMode fs.FileMode = 0o600
)

// errNotReadable means the account cannot read the channel.
var errNotReadable = errors.New("this account cannot read the channel")

// spike logs in, inspects the channel, lists documents and optionally
// downloads one, filling sum as it goes. stderr must already redact.
func spike(ctx context.Context, cfg config, stdin io.Reader, stdout, stderr io.Writer, red *redactor, sum *summary) error {
	storage, err := newFileSession(cfg.Session)
	if err != nil {
		return err
	}
	if storage.tightened {
		_, _ = fmt.Fprintf(stderr, "WARNING: the session file %q was readable by others and has been set to 0600. "+
			"Someone may have copied it: terminate unknown sessions in Telegram (Settings > Devices).\n", cfg.Session)
	}
	if err := cleanStaleTemps(cfg, storage, stdout); err != nil {
		return err
	}
	hadSession := storage.exists()

	// The flood wait middleware wraps every request, including file
	// requests through FileDC. The rate limiter wraps only metadata
	// requests (see meta below): Options.Middlewares also wraps FileDC
	// invokers, and limiting upload.getFile would cap the measured
	// throughput.
	waiter := floodwait.NewWaiter().WithCallback(func(_ context.Context, w floodwait.FloodWait) {
		_, _ = fmt.Fprintf(stderr, "Flood wait: %s before retrying %s\n", w.Duration, w.Name)
	})
	client := telegram.NewClient(cfg.APIID, string(cfg.APIHash), telegram.Options{
		SessionStorage: storage,
		NoUpdates:      true,
		Middlewares:    []telegram.Middleware{waiter},
		OnAuthLost: func(_ context.Context, err error) error {
			_, _ = fmt.Fprintf(stderr, "Authorization lost: %v\n", err)
			return errors.New("authorization lost; delete the session file and log in again")
		},
		OnFrozen: func(_ context.Context, st telegram.FreezeState) {
			_, _ = fmt.Fprintf(stderr, "Account is FROZEN since %s until %s; appeal: %s\n",
				st.Since.Format(time.RFC3339), st.Until.Format(time.RFC3339), st.AppealURL)
		},
	})
	meta := tg.NewClient(ratelimit.New(rate.Every(rateEvery), rateBurst).Handle(client))
	sum.Limits = fmt.Sprintf("flood wait on all requests; metadata (resolve, search, getMessages) 1 req/%s burst %d; "+
		"login unthrottled; file parts bounded only by -threads %d", rateEvery, rateBurst, cfg.Threads)

	return waiter.Run(ctx, func(ctx context.Context) error {
		return client.Run(ctx, func(ctx context.Context) error {
			if err := login(ctx, client, cfg, hadSession, stdin, stdout, red, sum); err != nil {
				return err
			}
			return inspect(ctx, client, meta, cfg, stdout, sum)
		})
	})
}

// cleanStaleTemps removes temporary files this tool left behind in the
// session and output directories.
func cleanStaleTemps(cfg config, storage *fileSession, stdout io.Writer) error {
	n1, err := removeStaleTemps(storage.dir, storage.tempPattern())
	if err != nil {
		return err
	}
	n2, err := removeStaleTemps(cfg.Out, downloadTempRe)
	if err != nil {
		return err
	}
	if n1+n2 > 0 {
		_, _ = fmt.Fprintf(stdout, "Removed %d stale temporary file(s) (%d session, %d download).\n", n1+n2, n1, n2)
	}
	return nil
}

// login reuses the stored session or runs the code (+2FA) flow.
func login(ctx context.Context, client *telegram.Client, cfg config, hadSession bool, stdin io.Reader, stdout io.Writer, red *redactor, sum *summary) error {
	status, err := client.Auth().Status(ctx)
	if err != nil {
		return fmt.Errorf("checking authorization status: %w", err)
	}
	ta := newTerminalAuth(string(cfg.Phone), stdin, stdout, func(s string) { red.add(s) })
	if err := client.Auth().IfNecessary(ctx, auth.NewFlow(ta, auth.SendCodeOptions{})); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	switch {
	case status.Authorized:
		sum.SessionReused = "yes"
	case hadSession:
		sum.SessionReused = "no (session file present but not authorized)"
	default:
		sum.SessionReused = "no (no session file)"
	}
	sum.LoginMethod = ta.used.String()
	_, _ = fmt.Fprintf(stdout, "Logged in (%s).\n", sum.LoginMethod)
	return nil
}

// inspect resolves the channel, checks protection, lists documents and
// downloads one if asked. meta is the rate-limited API for metadata calls.
func inspect(ctx context.Context, client *telegram.Client, meta *tg.Client, cfg config, stdout io.Writer, sum *summary) error {
	ch, err := resolveChannel(ctx, meta, cfg.Channel)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Channel %q: id=%d broadcast=%t megagroup=%t member=%t noforwards=%t\n",
		ch.Title, ch.ID, ch.Broadcast, ch.Megagroup, !ch.Left, ch.Noforwards)

	if allowed, reason := downloadDecision(protection{ChannelNoforwards: ch.Noforwards}); !allowed {
		sum.ChannelProtected = "yes"
		sum.Download = "not attempted: " + reason
		_, _ = fmt.Fprintf(stdout, "The %s. Listing and downloading nothing.\n", reason)
		return nil
	}
	sum.ChannelProtected = "no"

	inputPeer := &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
	if err := listDocuments(ctx, meta, inputPeer, cfg, stdout, sum); err != nil {
		return err
	}

	if cfg.Download == 0 {
		sum.Download = "not requested"
		return nil
	}
	return downloadMessage(ctx, client, meta, ch, cfg, stdout, sum)
}

// resolveChannel resolves a public username without joining.
func resolveChannel(ctx context.Context, api *tg.Client, username string) (*tg.Channel, error) {
	res, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: username})
	switch {
	case tgerr.Is(err, "USERNAME_NOT_OCCUPIED", "USERNAME_INVALID"):
		return nil, fmt.Errorf("resolving @%s: no such public username", username)
	case err != nil:
		return nil, fmt.Errorf("resolving @%s: %w", username, err)
	}
	pc, ok := res.Peer.(*tg.PeerChannel)
	if !ok {
		return nil, fmt.Errorf("@%s is not a channel (%T)", username, res.Peer)
	}
	for _, c := range res.Chats {
		switch c := c.(type) {
		case *tg.Channel:
			if c.ID != pc.ChannelID {
				continue
			}
			if c.Min {
				return nil, fmt.Errorf("@%s resolved to a min channel without access hash", username)
			}
			return c, nil
		case *tg.ChannelForbidden:
			if c.ID == pc.ChannelID {
				return nil, fmt.Errorf("%w @%s: channel is forbidden (banned or private)", errNotReadable, username)
			}
		}
	}
	return nil, fmt.Errorf("@%s: channel missing from the resolve result", username)
}

// listDocuments prints up to cfg.Limit documents matching cfg.MIME.
func listDocuments(ctx context.Context, api *tg.Client, inputPeer tg.InputPeerClass, cfg config, stdout io.Writer, sum *summary) error {
	mime := cfg.MIME
	if mime == "" {
		mime = "any"
	}
	_, _ = fmt.Fprintf(stdout, "\nDocuments (MIME %s, up to %d):\n", mime, cfg.Limit)
	_, _ = fmt.Fprintf(stdout, "%-10s  %-20s  %-12s  %-10s  %-24s  %s\n", "MSG_ID", "DATE (UTC)", "SIZE", "NOFORWARDS", "MIME", "NAME")

	iter := messages.NewQueryBuilder(api).Search(inputPeer).Document().BatchSize(searchBatch).Iter()
	scanned := 0
	for sum.Listed < cfg.Limit && scanned < maxScanned && iter.Next(ctx) {
		elem := iter.Value()
		doc, ok := elem.Document()
		if !ok {
			continue
		}
		scanned++
		if !mimeMatches(cfg.MIME, doc.MimeType) {
			continue
		}
		msg, ok := elem.Msg.(*tg.Message)
		if !ok {
			continue
		}
		sum.Listed++
		_, _ = fmt.Fprintf(stdout, "%-10d  %-20s  %-12d  %-10t  %-24q  %q\n",
			msg.ID, time.Unix(int64(msg.Date), 0).UTC().Format(time.DateTime), doc.Size, msg.Noforwards, doc.MimeType, documentName(doc))
	}
	if err := iter.Err(); err != nil {
		if tgerr.Is(err, "CHANNEL_PRIVATE", "CHANNEL_INVALID", "CHAT_ADMIN_REQUIRED", "USER_BANNED_IN_CHANNEL") {
			return fmt.Errorf("%w: %w", errNotReadable, err)
		}
		return fmt.Errorf("searching documents: %w", err)
	}
	if scanned >= maxScanned && sum.Listed < cfg.Limit {
		_, _ = fmt.Fprintf(stdout, "Stopped after scanning %d documents.\n", maxScanned)
	}
	_, _ = fmt.Fprintf(stdout, "Listed %d of %d documents scanned.\n", sum.Listed, scanned)
	return nil
}

// documentName returns the file name attribute, or "" if there is none.
func documentName(doc *tg.Document) string {
	for _, a := range doc.Attributes {
		if fn, ok := a.(*tg.DocumentAttributeFilename); ok {
			return fn.FileName
		}
	}
	return ""
}

// downloadMessage fetches one message, checks protection and downloads its
// document.
func downloadMessage(ctx context.Context, client *telegram.Client, meta *tg.Client, ch *tg.Channel, cfg config, stdout io.Writer, sum *summary) error {
	res, err := meta.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: cfg.Download}},
	})
	if err != nil {
		sum.Download = "failed: fetching message"
		if tgerr.Is(err, "CHANNEL_PRIVATE", "CHANNEL_INVALID") {
			return fmt.Errorf("%w: %w", errNotReadable, err)
		}
		return fmt.Errorf("fetching message %d: %w", cfg.Download, err)
	}
	var msg *tg.Message
	if mod, ok := res.AsModified(); ok {
		for _, m := range mod.GetMessages() {
			if m, ok := m.(*tg.Message); ok && m.ID == cfg.Download {
				msg = m
			}
		}
	}
	if msg == nil {
		sum.Download = "failed: message not found"
		return fmt.Errorf("message %d not found in the channel", cfg.Download)
	}

	if allowed, reason := downloadDecision(protection{ChannelNoforwards: ch.Noforwards, MessageNoforwards: msg.Noforwards}); !allowed {
		sum.Download = "refused: " + reason
		_, _ = fmt.Fprintf(stdout, "\nRefusing to download message %d: %s.\n", msg.ID, reason)
		return nil
	}

	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		sum.Download = "failed: no document"
		return fmt.Errorf("message %d has no document (%T)", msg.ID, msg.Media)
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		sum.Download = "failed: document empty"
		return fmt.Errorf("message %d: document is not available (%T)", msg.ID, media.Document)
	}
	return downloadDocument(ctx, client, ch.ID, msg.ID, doc, cfg, stdout, sum)
}

// downloadDocument checks size and free space, then downloads doc through
// the FileDC pool of its DC into cfg.Out with hash verification.
func downloadDocument(ctx context.Context, client *telegram.Client, channelID int64, msgID int, doc *tg.Document, cfg config, stdout io.Writer, sum *summary) error {
	if err := checkDocSize(doc.Size, cfg.MaxBytes); err != nil {
		sum.Download = "refused: " + err.Error()
		return err
	}
	if err := os.MkdirAll(cfg.Out, outDirMode); err != nil {
		return fmt.Errorf("creating output directory: %w", err)
	}
	free, known, err := freeBytes(cfg.Out)
	if err != nil {
		return err
	}
	if known {
		if err := checkSpace(free, doc.Size); err != nil {
			sum.Download = "refused: " + err.Error()
			return err
		}
	}
	root, err := os.OpenRoot(cfg.Out)
	if err != nil {
		return fmt.Errorf("opening output directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	// Always the FileDC pool, also for the home DC: it is the path the
	// service will use for file requests.
	inv, err := client.FileDC(ctx, doc.DCID)
	if err != nil {
		sum.Download = "failed: file DC"
		return fmt.Errorf("connecting to file DC %d: %w", doc.DCID, err)
	}
	homeDC := client.Config().ThisDC
	route := fmt.Sprintf("FileDC pool of DC %d (home DC %d)", doc.DCID, homeDC)
	tracker := &hashTracker{Client: tg.NewClient(inv)}

	final := finalFileName(channelID, msgID, documentName(doc))
	_, _ = fmt.Fprintf(stdout, "\nDownloading message %d: %q, %d bytes, via %s, %d thread(s)\n",
		msgID, documentName(doc), doc.Size, route, cfg.Threads)

	start := time.Now()
	dlErr := writeAtomically(ctx, root, final, doc.Size, func(ctx context.Context, w io.WriterAt) error {
		_, err := downloader.NewDownloader().
			Download(tracker, doc.AsInputDocumentFileLocation("")).
			WithVerify(true).
			WithThreads(cfg.Threads).
			WithSize(doc.Size).
			WithProgress(newProgress(stdout)).
			Parallel(ctx, w)
		return err
	})
	elapsed := time.Since(start)

	verify, ok := classifyDownload(dlErr, tracker.stats())
	if !ok {
		sum.Download = fmt.Sprintf("failed via %s: %s: %v", route, verify, dlErr)
		if errors.Is(dlErr, context.Canceled) {
			return dlErr
		}
		return fmt.Errorf("download (%s): %w", verify, dlErr)
	}
	path := filepath.Join(cfg.Out, final)
	sum.Download = fmt.Sprintf("ok via %s, %s, saved as %q", route, verify, path)
	sum.Throughput = formatThroughput(doc.Size, elapsed) + fmt.Sprintf(", %d thread(s)", cfg.Threads)
	_, _ = fmt.Fprintf(stdout, "Saved %q: %s, %s.\n", path, sum.Throughput, verify)
	return nil
}
