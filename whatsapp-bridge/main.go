package main

import (
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"mime"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Runtime settings, all overridable from the environment. The defaults suit a normal install.
var (
	storeDir      = envString("WA_STORE_DIR", "store")
	bridgeHost    = envString("WA_BRIDGE_HOST", "127.0.0.1")
	bridgePort    = envInt("WA_BRIDGE_PORT", 8080)
	bridgeToken   = os.Getenv("WA_BRIDGE_TOKEN")      // every /api call must send it as X-Bridge-Token (generated on first start when unset)
	retentionDays = envInt("WA_RETENTION_DAYS", 0)    // 0 keeps everything
	mediaDays     = envInt("WA_MEDIA_CACHE_DAYS", 30) // downloaded media files are a cache (0 keeps them forever)
	pairPhone     = os.Getenv("WA_PAIR_PHONE")        // optional: link with a phone-number code instead of a QR
)

func envString(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		fmt.Printf("%s=%q is not a number, using %d\n", name, v, def)
		return def
	}
	return n
}

// retentionCutoff is the oldest timestamp still kept, or the zero time when retention is off.
func retentionCutoff() time.Time {
	if retentionDays <= 0 {
		return time.Time{}
	}
	return time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour).Truncate(time.Second)
}

// resolvePN maps a hidden LID address to the phone-number JID when the mapping is known,
// so chats and senders are stored (and searchable) by phone number.
func resolvePN(client *whatsmeow.Client, jid types.JID) types.JID {
	if jid.Server != types.HiddenUserServer {
		return jid
	}
	pn, err := client.Store.LIDs.GetPNForLID(context.Background(), jid)
	if err != nil || pn.IsEmpty() {
		return jid
	}
	return pn.ToNonAD()
}

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	// Open SQLite database for messages. WAL lets the MCP server read while the bridge writes.
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(storeDir, "messages.db")+"?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			last_message_time TIMESTAMP
		);
		
		CREATE TABLE IF NOT EXISTS messages (
			id TEXT,
			chat_jid TEXT,
			sender TEXT,
			content TEXT,
			timestamp TIMESTAMP,
			is_from_me BOOLEAN,
			media_type TEXT,
			filename TEXT,
			url TEXT,
			media_key BLOB,
			file_sha256 BLOB,
			file_enc_sha256 BLOB,
			file_length INTEGER,
			PRIMARY KEY (id, chat_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		);
	`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// PurgeExpired deletes messages older than the retention window, chats left with no
// messages, and downloaded media older than the media cache window.
func (store *MessageStore) PurgeExpired() {
	if cutoff := retentionCutoff(); !cutoff.IsZero() {
		res, err := store.db.Exec("DELETE FROM messages WHERE timestamp < ?", cutoff)
		if err != nil {
			fmt.Printf("Retention purge failed: %v\n", err)
		} else if n, _ := res.RowsAffected(); n > 0 {
			fmt.Printf("Retention purge: deleted %d messages older than %d days\n", n, retentionDays)
		}
		store.db.Exec("DELETE FROM chats WHERE last_message_time < ? AND jid NOT IN (SELECT DISTINCT chat_jid FROM messages)", cutoff)
	}
	if mediaDays > 0 {
		purgeMediaCache(mediaDir(), time.Now().Add(-time.Duration(mediaDays)*24*time.Hour))
	}
}

// purgeMediaCache deletes downloaded files older than cutoff. It only ever looks inside root
// (<store>/media/<chat>/<file>), so the session, the message database and anything else in the
// store folder are never touched.
func purgeMediaCache(root string, cutoff time.Time) {
	chats, _ := os.ReadDir(root)
	for _, c := range chats {
		if !c.IsDir() {
			continue
		}
		dir := filepath.Join(root, c.Name())
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if info, err := f.Info(); err == nil && f.Type().IsRegular() && info.ModTime().Before(cutoff) {
				os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
}

// Store a chat in the database. History sync delivers messages out of order, so the last
// message time only ever moves forward, and a real name never gets replaced by a blank one.
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		`INSERT INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			name = COALESCE(NULLIF(excluded.name, ''), chats.name),
			last_message_time = MAX(COALESCE(chats.last_message_time, ''), excluded.last_message_time)`,
		jid, name, lastMessageTime.UTC(),
	)
	return err
}

// BackfillChatNames replaces placeholder chat names (bare numbers, "Group 123...") once contact
// names and group info are known - history sync usually lands before the contact app-state sync.
func (store *MessageStore) BackfillChatNames(client *whatsmeow.Client) {
	rows, err := store.db.Query(`SELECT jid FROM chats WHERE name IS NULL OR name = ''
		OR TRIM(name, '0123456789') = '' OR name LIKE 'Group %'`)
	if err != nil {
		return
	}
	var jids []string
	for rows.Next() {
		var j string
		if rows.Scan(&j) == nil {
			jids = append(jids, j)
		}
	}
	rows.Close()

	updated := 0
	for _, j := range jids {
		jid, err := types.ParseJID(j)
		if err != nil {
			continue
		}
		name := ""
		if jid.Server == types.GroupServer {
			if info, err := client.GetGroupInfo(context.Background(), jid); err == nil {
				name = info.Name
			}
		} else if c, err := client.Store.Contacts.GetContact(context.Background(), jid); err == nil {
			switch {
			case c.FullName != "":
				name = c.FullName
			case c.PushName != "":
				name = c.PushName
			case c.BusinessName != "":
				name = c.BusinessName
			}
		}
		if name != "" {
			if _, err := store.db.Exec("UPDATE chats SET name = ? WHERE jid = ?", name, j); err == nil {
				updated++
			}
		}
	}
	if updated > 0 {
		fmt.Printf("Chat names filled in: %d\n", updated)
	}
}

// UpdateMessageContent applies an edit to a stored message; false when the original is not stored.
func (store *MessageStore) UpdateMessageContent(id, chatJID, content string) bool {
	res, err := store.db.Exec("UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ?", content, id, chatJID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// Store a message in the database
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	// Never store anything already outside the retention window (e.g. old history sync)
	timestamp = timestamp.UTC()
	if cutoff := retentionCutoff(); !cutoff.IsZero() && timestamp.Before(cutoff) {
		return nil
	}

	_, err := store.db.Exec(
		`INSERT OR REPLACE INTO messages 
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	switch {
	case msg.GetConversation() != "":
		return msg.GetConversation()
	case msg.GetExtendedTextMessage() != nil:
		return msg.GetExtendedTextMessage().GetText()
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetCaption()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetCaption()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetCaption()
	case msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
		return extractTextContent(msg.GetDocumentWithCaptionMessage().GetMessage())
	case msg.GetButtonsResponseMessage() != nil:
		return msg.GetButtonsResponseMessage().GetSelectedDisplayText()
	case msg.GetListResponseMessage() != nil:
		return msg.GetListResponseMessage().GetTitle()
	case msg.GetTemplateButtonReplyMessage() != nil:
		return msg.GetTemplateButtonReplyMessage().GetSelectedDisplayText()
	case msg.GetButtonsMessage() != nil:
		return msg.GetButtonsMessage().GetContentText()
	case msg.GetTemplateMessage().GetHydratedTemplate() != nil:
		return msg.GetTemplateMessage().GetHydratedTemplate().GetHydratedContentText()
	case msg.GetInteractiveMessage().GetBody() != nil:
		return msg.GetInteractiveMessage().GetBody().GetText()
	case msg.GetContactMessage() != nil:
		return "[contact card] " + msg.GetContactMessage().GetDisplayName()
	case msg.GetLocationMessage() != nil:
		return strings.TrimSpace("[location] " + msg.GetLocationMessage().GetName() + " " + msg.GetLocationMessage().GetAddress())
	case msg.GetPollCreationMessage() != nil:
		return "[poll] " + msg.GetPollCreationMessage().GetName()
	case msg.GetPollCreationMessageV3() != nil:
		return "[poll] " + msg.GetPollCreationMessageV3().GetName()
	}
	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

const bridgeTokenFile = "bridge-token"

// mediaDir is where downloaded files go: <store>/media/<chat>/<message id>_<file name>.
func mediaDir() string { return filepath.Join(storeDir, "media") }

// ensureBridgeToken makes sure the API has a secret. WA_BRIDGE_TOKEN wins; otherwise the token is read
// from <store>/bridge-token, and on the very first start a random 32-byte one is created there. The MCP
// server reads the same file, so nothing has to be set up by hand.
func ensureBridgeToken() error {
	if bridgeToken != "" {
		return nil
	}
	path := filepath.Join(storeDir, bridgeTokenFile)
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			bridgeToken = t
			return nil
		}
	}
	buf := make([]byte, 32)
	if _, err := crand.Read(buf); err != nil {
		return fmt.Errorf("could not create a bridge token: %v", err)
	}
	token := hex.EncodeToString(buf)
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		return fmt.Errorf("could not create the store folder: %v", err)
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		return fmt.Errorf("could not write %s: %v", path, err)
	}
	bridgeToken = token
	return nil
}

// normForCompare makes path comparison case-insensitive where the file system is.
func normForCompare(p string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(p)
	}
	return p
}

// isInside reports whether target is base itself or lies below it (both already absolute and resolved).
func isInside(base, target string) bool {
	rel, err := filepath.Rel(normForCompare(base), normForCompare(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// resolvePath returns the absolute path with symlinks resolved; a missing path is an error.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// isSessionFileName matches the bridge's own private files (databases and the API token) by name.
func isSessionFileName(base string) bool {
	b := strings.ToLower(base)
	if ok, _ := filepath.Match("*.db*", b); ok {
		return true
	}
	return strings.HasPrefix(b, bridgeTokenFile)
}

// validateMediaPath decides whether a file may be sent. It returns the resolved absolute path.
// Rules: the path must be absolute and exist; databases and the token file are never sent; inside the
// store folder only the media folder may be sent; and WA_OUTBOX_DIR, when set, limits sending to that folder.
func validateMediaPath(mediaPath string) (string, error) {
	if !filepath.IsAbs(mediaPath) {
		return "", fmt.Errorf("media_path must be an absolute path (got %q)", mediaPath)
	}
	resolved, err := resolvePath(mediaPath)
	if err != nil {
		return "", fmt.Errorf("media file not found: %s", mediaPath)
	}
	for _, name := range []string{filepath.Base(mediaPath), filepath.Base(resolved)} {
		if isSessionFileName(name) {
			return "", errors.New("refusing to send this file: it looks like a WhatsApp session, database or token file")
		}
	}
	if store, err := resolvePath(storeDir); err == nil && isInside(store, resolved) {
		if media, err := resolvePath(mediaDir()); err != nil || !isInside(media, resolved) {
			return "", errors.New("refusing to send this file: files in the store folder are private, only downloaded media may be sent from it")
		}
	}
	if outboxDir := envString("WA_OUTBOX_DIR", ""); outboxDir != "" {
		outbox, err := resolvePath(outboxDir)
		if err != nil || !isInside(outbox, resolved) {
			return "", errors.New("media path is outside the outbox folder")
		}
	}
	return resolved, nil
}

// safeComponent turns text from a stranger (a file name, a chat id) into one safe file or folder name:
// no path parts, no characters Windows forbids, no leading or trailing dots, a bounded length.
func safeComponent(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\\", "/")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimLeft(strings.TrimRight(b.String(), ". "), ". ")
	if r := []rune(out); len(r) > maxRunes {
		ext := []rune(filepath.Ext(out))
		if len(ext) > 12 {
			ext = nil
		}
		out = string(r[:maxRunes-len(ext)]) + string(ext)
	}
	if out == "" {
		return "file"
	}
	return out
}

// safeID reduces a message id to letters, digits, dash and underscore.
func safeID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "msg"
	}
	return b.String()
}

// localMediaName is the file name a downloaded attachment gets on disk. The message id comes first, so
// two messages never share a file (album photos, repeated document names, history sync in one second).
func localMediaName(messageID, filename string) string {
	return safeID(messageID) + "_" + safeComponent(filename, 120)
}

// Function to send a WhatsApp message
func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	// Create JID for recipient
	var recipientJID types.JID
	var err error

	// Check if recipient is a JID
	isJID := strings.Contains(recipient, "@")

	if isJID {
		// Parse the JID string
		recipientJID, err = types.ParseJID(recipient)
		if err != nil {
			return false, fmt.Sprintf("Error parsing JID: %v", err)
		}
	} else {
		// Create JID from phone number
		recipientJID = types.JID{
			User:   recipient,
			Server: "s.whatsapp.net", // For personal chats
		}
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		checked, err := validateMediaPath(mediaPath)
		if err != nil {
			return false, err.Error()
		}
		mediaPath = checked

		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.TrimPrefix(strings.ToLower(filepath.Ext(mediaPath)), ".")
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		case "pdf":
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/pdf"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		resp, err := client.Upload(context.Background(), mediaData, mediaType)
		if err != nil {
			return false, fmt.Sprintf("Error uploading media: %v", err)
		}

		// Metadata only: the upload response holds the media URL and key, never log it.
		fmt.Printf("SEND media uploaded type=%s bytes=%d\n", mimeType, len(mediaData))

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(filepath.Base(mediaPath)),
				FileName:      proto.String(filepath.Base(mediaPath)),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg.Conversation = proto.String(message)
	}

	// Send message
	_, err = client.SendMessage(context.Background(), recipientJID, msg)

	if err != nil {
		return false, fmt.Sprintf("Error sending message: %v", err)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := doc.GetFileName()
		if filename == "" {
			filename = "document_" + time.Now().Format("20060102_150405")
		}
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

// storeMessageEvent saves one message - live, or parsed from history sync with ParseWebMessage
// (which unwraps disappearing, view-once, edited and device-sent wrappers). conversation is the
// history-sync conversation when there is one, for group names. Returns true when stored.
func storeMessageEvent(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, conversation interface{}, logger waLog.Logger) bool {
	// Keyed by phone number where WhatsApp only gave us a LID
	chat := resolvePN(client, msg.Info.Chat)
	chatJID := chat.String()
	senderJID := msg.Info.Sender
	if senderJID.Server == types.HiddenUserServer && !msg.Info.SenderAlt.IsEmpty() {
		senderJID = msg.Info.SenderAlt
	}
	sender := resolvePN(client, senderJID).User

	id := msg.Info.ID
	body := msg.Message
	if pm := body.GetProtocolMessage(); pm != nil && pm.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT {
		id = pm.GetKey().GetID()
		body = pm.GetEditedMessage()
		if content := extractTextContent(body); content != "" && messageStore.UpdateMessageContent(id, chatJID, content) {
			return true
		}
	}

	if inner := body.GetDocumentWithCaptionMessage().GetMessage(); inner != nil {
		body = inner
	}

	content := extractTextContent(body)
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(body)
	if content == "" && mediaType == "" {
		return false
	}
	if cutoff := retentionCutoff(); !cutoff.IsZero() && msg.Info.Timestamp.Before(cutoff) {
		return false
	}

	// A direct chat's best fallback name is the contact's own push name
	fallbackName := sender
	if !msg.Info.IsFromMe && !msg.Info.IsGroup && msg.Info.PushName != "" {
		fallbackName = msg.Info.PushName
	}
	name := GetChatName(client, messageStore, chat, chatJID, conversation, fallbackName, logger)
	if err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp); err != nil {
		logger.Warnf("Failed to store chat: %v", err)
		return false
	}

	err := messageStore.StoreMessage(id, chatJID, sender, content, msg.Info.Timestamp, msg.Info.IsFromMe,
		mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength)
	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
		return false
	}
	return true
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	if !storeMessageEvent(client, messageStore, msg, nil, logger) {
		return
	}
	direction := "←"
	if msg.Info.IsFromMe {
		direction = "→"
	}
	// Log metadata only - message text and names stay in the database, not in this window
	fmt.Printf("[%s] %s message stored\n", msg.Info.Timestamp.Format("2006-01-02 15:04:05"), direction)
}

func mediaTypeOrText(mediaType string) string {
	if mediaType == "" {
		return "text"
	}
	return mediaType
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := filepath.Join(mediaDir(), safeComponent(chatJID, 100))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}

	// Generate a local path for the file: message id + sanitised name (names come from the sender)
	localPath = filepath.Join(chatDir, localMediaName(messageID, filename))

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if _, err := os.Stat(localPath); err == nil {
		// File exists, return it
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	fmt.Printf("Attempting to download media for message %s in chat %s...\n", messageID, chatJID)

	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	directPath := extractDirectPathFromURL(url)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var mediaData []byte
	if linkExpired(url) {
		// Do not even try: an expired link returns a placeholder that fails the hash check on every host.
		err = whatsmeow.ErrMediaDownloadFailedWith403
	} else {
		mediaData, err = client.DownloadMediaWithPath(ctx, directPath, fileEncSHA256, fileSHA256, mediaKey, waMediaType, "", false)
	}
	if err != nil && isExpiredMediaErr(err) && !envBool("WA_MEDIA_REUPLOAD") {
		// Re-upload from the phone is off by default: in testing the phone answered, but the file it
		// re-uploaded failed the HMAC check with the message's media key, so it could not be verified.
		return false, "", "", "", errors.New("this file is older than about 30 days and WhatsApp no longer serves it; open it on the phone or ask the sender to send it again")
	}
	if err != nil && isExpiredMediaErr(err) {
		// The signed link has expired (older than about 30 days): ask your phone to upload it again.
		fmt.Printf("Media link expired for message %s, asking the phone to re-upload...\n", messageID)
		newPath, newSecret, retryErr := requestMediaReupload(ctx, client, messageStore, messageID, chatJID, mediaKey)
		if retryErr != nil {
			return false, "", "", "", fmt.Errorf("file is no longer on WhatsApp's servers and the phone could not re-upload it: %v", retryErr)
		}
		fmt.Printf("MEDIA reupload path for message %s: query=%t len=%d\n", messageID, strings.Contains(newPath, "?"), len(newPath))
		if !strings.Contains(newPath, "?") {
			newPath += "?" // whatsmeow appends "&hash=..." to the path
		}
		// The phone re-encrypts the file, so check HMAC + plaintext hash instead of the old ciphertext hash.
		mediaData, err = downloadReuploaded(ctx, newPath, fileEncSHA256, fileSHA256, mediaKey, newSecret, waMediaType)
		if err == nil {
			// Remember the fresh link so the next download of this file needs no re-upload.
			messageStore.db.Exec("UPDATE messages SET url = ? WHERE id = ? AND chat_jid = ?", "https://mmg.whatsapp.net"+newPath, messageID, chatJID)
			fmt.Printf("MEDIA reupload ok for message %s\n", messageID)
		}
	}
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file (write aside, then rename, so a half-written file is never served)
	tmpPath := localPath + ".part"
	if err := os.WriteFile(tmpPath, mediaData, 0600); err != nil {
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}
	if err := os.Rename(tmpPath, localPath); err != nil {
		os.Remove(tmpPath)
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}

	fmt.Printf("Successfully downloaded %s media to %s (%d bytes)\n", mediaType, absPath, len(mediaData))
	return true, mediaType, filename, absPath, nil
}

// linkExpired reports whether a stored WhatsApp media URL is past its signed expiry (the oe= parameter,
// hex Unix seconds, about 30 days after the message).
func linkExpired(rawURL string) bool {
	u, err := neturl.Parse(rawURL)
	if err != nil {
		return false
	}
	oe := u.Query().Get("oe")
	if oe == "" {
		return false
	}
	secs, err := strconv.ParseInt(oe, 16, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix() > secs
}

func envBool(name string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	return v == "1" || v == "true" || v == "yes"
}

func isExpiredMediaErr(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// mediaRetryWaiters: message ID -> channel that receives the phone's answer to a re-upload request.
var mediaRetryWaiters sync.Map

func deliverMediaRetry(evt *events.MediaRetry) {
	if ch, ok := mediaRetryWaiters.Load(string(evt.MessageID)); ok {
		select {
		case ch.(chan *events.MediaRetry) <- evt:
		default:
		}
	}
}

// requestMediaReupload sends WhatsApp's media retry receipt (what WhatsApp Web does for old files)
// and waits for the phone's answer. It returns the new direct path. It only works while the phone
// still has the file.
func requestMediaReupload(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, mediaKey []byte) (string, []byte, error) {
	var sender string
	var isFromMe bool
	if err := messageStore.db.QueryRow("SELECT sender, is_from_me FROM messages WHERE id = ? AND chat_jid = ?", messageID, chatJID).Scan(&sender, &isFromMe); err != nil {
		return "", nil, fmt.Errorf("message not found: %v", err)
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return "", nil, fmt.Errorf("bad chat JID: %v", err)
	}
	chats := []types.JID{chat}
	// The phone may know the chat by its other address (phone number vs hidden LID): try that second.
	if chat.Server == types.HiddenUserServer {
		if pn, e := client.Store.LIDs.GetPNForLID(ctx, chat); e == nil && !pn.IsEmpty() {
			chats = append(chats, pn.ToNonAD())
		}
	} else if chat.Server == types.DefaultUserServer {
		if lid, e := client.Store.LIDs.GetLIDForPN(ctx, chat); e == nil && !lid.IsEmpty() {
			chats = append(chats, lid.ToNonAD())
		}
	}

	ch := make(chan *events.MediaRetry, 1)
	mediaRetryWaiters.Store(messageID, ch)
	defer mediaRetryWaiters.Delete(messageID)

	lastErr := errors.New("no answer from the phone")
	for _, c := range chats {
		info := &types.MessageInfo{ID: types.MessageID(messageID)}
		info.Chat = c
		info.IsFromMe = isFromMe
		info.IsGroup = c.Server == types.GroupServer
		if info.IsGroup && sender != "" {
			if strings.Contains(sender, "@") {
				info.Sender, _ = types.ParseJID(sender)
			} else {
				info.Sender = types.NewJID(sender, types.DefaultUserServer)
			}
		}
		if err := client.SendMediaRetryReceipt(ctx, info, mediaKey); err != nil {
			lastErr = fmt.Errorf("could not ask the phone: %v", err)
			continue
		}
		select {
		case evt := <-ch:
			notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
			if err != nil {
				lastErr = err
				continue
			}
			if notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
				lastErr = fmt.Errorf("phone answered %s", notif.GetResult().String())
				continue
			}
			return notif.GetDirectPath(), notif.GetMessageSecret(), nil
		case <-time.After(25 * time.Second):
			lastErr = errors.New("the phone did not answer within 25 seconds (is it online?)")
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
	}
	return "", nil, lastErr
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	pathPart := parts[1]

	// Keep the query string: WhatsApp only serves a file with its signed oh/oe parameters
	// (about 30 days valid), and whatsmeow appends "&hash=..." to this path, so it must keep its "?".
	return "/" + pathPart
}

// allowedHosts lists the Host header values the API accepts: only this computer, on the bridge's port.
// A web page cannot use another name (DNS rebinding) to reach the bridge.
func allowedHosts(port int, listenHost string) map[string]bool {
	p := strconv.Itoa(port)
	hosts := map[string]bool{"127.0.0.1:" + p: true, "localhost:" + p: true, "[::1]:" + p: true}
	if ip := net.ParseIP(listenHost); ip != nil && !ip.IsUnspecified() {
		hosts[strings.ToLower(net.JoinHostPort(listenHost, p))] = true
	}
	return hosts
}

// checkAPIRequest applies the rules every /api request must pass. It returns 0 when the request is
// allowed, otherwise the HTTP status and a short reason. Browsers cannot pass it: they always add an
// Origin (or Sec-Fetch-Site) header to cross-site requests, they cannot set a custom token header
// without a CORS preflight the bridge never approves, and DNS rebinding changes the Host header.
func checkAPIRequest(r *http.Request, token string, port int, listenHost string) (int, string) {
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		return http.StatusForbidden, "Forbidden: browser requests are not allowed"
	}
	if !allowedHosts(port, listenHost)[strings.ToLower(r.Host)] {
		return http.StatusForbidden, "Forbidden: unexpected Host header"
	}
	if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Bridge-Token")), []byte(token)) != 1 {
		return http.StatusUnauthorized, "Unauthorized"
	}
	if r.Method == http.MethodPost {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			return http.StatusUnsupportedMediaType, "Content-Type must be application/json"
		}
	}
	return 0, ""
}

// requireToken guards one /api route with checkAPIRequest (and caps the request body at 1 MB).
func requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if status, msg := checkAPIRequest(r, bridgeToken, bridgePort, bridgeHost); status != 0 {
			http.Error(w, msg, status)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		next(w, r)
	}
}

// Start a REST API server to expose the WhatsApp client functionality
func startRESTServer(client *whatsmeow.Client, messageStore *MessageStore, port int) {
	mux := http.NewServeMux()
	// Liveness for the MCP server and monitoring: reports whether WhatsApp is connected
	mux.HandleFunc("/api/health", requireToken(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"connected": client.IsConnected(), "logged_in": client.IsLoggedIn()})
	}))

	// Handler for sending messages
	mux.HandleFunc("/api/send", requireToken(func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		if req.MediaPath != "" {
			if _, err := validateMediaPath(req.MediaPath); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(SendMessageResponse{Success: false, Message: err.Error()})
				return
			}
		}

		// Audit line for every send attempt (recipient and size only, not the text)
		fmt.Printf("SEND request to=%s chars=%d media=%t\n", req.Recipient, len(req.Message), req.MediaPath != "")

		// Send the message
		success, message := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath)
		fmt.Printf("SEND result to=%s success=%t detail=%s\n", req.Recipient, success, message)
		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Set appropriate status code
		if !success {
			w.WriteHeader(http.StatusInternalServerError)
		}

		// Send response
		json.NewEncoder(w).Encode(SendMessageResponse{
			Success: success,
			Message: message,
		})
	}))

	// Handler for downloading media
	mux.HandleFunc("/api/download", requireToken(func(w http.ResponseWriter, r *http.Request) {
		// Only allow POST requests
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	}))

	// Start the server
	serverAddr := fmt.Sprintf("%s:%d", bridgeHost, port)
	fmt.Printf("Starting REST API server on %s...\n", serverAddr)

	// Run server in a goroutine so it doesn't block
	srv := &http.Server{Addr: serverAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

func main() {
	// Set up logger
	logger := waLog.Stdout("Client", "INFO", true)
	logger.Infof("Starting WhatsApp client...")

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeDir, 0700); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:"+filepath.Join(storeDir, "whatsapp.db")+"?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}
	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.MediaRetry:
			// The phone's answer to a re-upload request (requestMediaReupload)
			deliverMediaRetry(v)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.AppStateSyncComplete:
			// Contact names usually arrive here, after the history sync
			go messageStore.BackfillChatNames(client)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			// Exit; start the bridge again to link a new session (delete store/whatsapp.db first)
			logger.Errorf("Device logged out (unlinked from the phone); exiting. Delete store/whatsapp.db and start the bridge again to link once more.")
			os.Exit(2)
		}
	})

	// The API needs a token: use WA_BRIDGE_TOKEN, or the one in <store>/bridge-token (created on first start).
	// It starts before linking, so the MCP server can tell "bridge running, phone not linked yet" from "bridge not running".
	if err := ensureBridgeToken(); err != nil {
		logger.Errorf("%v", err)
		return
	}
	startRESTServer(client, messageStore, bridgePort)

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Print QR code for pairing with phone. A phone-number pairing code (WA_PAIR_PHONE) must be
		// requested only after the first QR event, once the pairing session is ready.
		pairRequested := false
		qrFile := os.Getenv("WA_QR_FILE") // optional: latest QR payload, for rendering as an image
		for evt := range qrChan {
			if evt.Event == "code" {
				if qrFile != "" {
					os.WriteFile(qrFile, []byte(evt.Code), 0600)
				}
				if pairPhone != "" {
					if !pairRequested {
						pairRequested = true
						code, err := client.PairPhone(context.Background(), pairPhone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
						if err != nil {
							logger.Errorf("Failed to request pairing code: %v", err)
						} else {
							fmt.Printf("\nPAIRING CODE: %s\nOn your phone: WhatsApp > Linked devices > Link a device > Link with phone number instead\n", code)
						}
					}
				} else {
					fmt.Println("\nScan this QR code with your WhatsApp app:")
					qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				}
			} else if evt.Event == "success" {
				if qrFile != "" {
					os.Remove(qrFile)
				}
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp!")

	// Enforce the retention window now and then hourly
	go func() {
		for {
			messageStore.PurgeExpired()
			messageStore.BackfillChatNames(client)
			time.Sleep(time.Hour)
		}
	}()

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" && strings.Trim(existingName, "0123456789") != "" {
		// Chat exists with a real name (not just a number), use that
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

	} else {
		// This is an individual contact: saved name, then their own WhatsApp name, then number
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if err == nil && contact.PushName != "" {
			name = contact.PushName
		} else if err == nil && contact.BusinessName != "" {
			name = contact.BusinessName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount, skipped := 0, 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		// The raw (possibly LID) chat JID: ParseWebMessage needs it to work out senders
		rawJID, err := types.ParseJID(*conversation.ID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", *conversation.ID, err)
			continue
		}

		for _, hmsg := range conversation.Messages {
			if hmsg == nil || hmsg.GetMessage() == nil {
				continue
			}
			evt, err := client.ParseWebMessage(rawJID, hmsg.GetMessage())
			if err != nil {
				skipped++
				continue
			}
			if storeMessageEvent(client, messageStore, evt, conversation, logger) {
				syncedCount++
			} else {
				skipped++
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages (%d skipped: no text/media, too old, or unparseable).\n", syncedCount, skipped)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}
