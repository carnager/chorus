package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-signal/pkg/libsignalgo"
	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/events"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/backuppb"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	signalstore "go.mau.fi/mautrix-signal/pkg/signalmeow/store"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/types"
	"go.mau.fi/util/dbutil"
	"go.mau.fi/util/ptr"
	_ "golang.org/x/image/webp"
)

type typingState struct {
	sender string
	until  time.Time
}

type Signal struct {
	container *signalstore.Container
	sessionDB *sql.DB
	log       zerolog.Logger

	cliMu     sync.RWMutex
	cli       *signalmeow.Client
	connected atomic.Bool

	store    *ScopedStore
	ui       UI
	mediaDir string
	avatars  *ScopedAvatars
	links    *Links

	stopCtx    context.Context
	stopCancel context.CancelFunc

	presMu sync.Mutex
	typing map[string]typingState

	typeMu    sync.Mutex
	typeChat  string
	typeSent  time.Time
	typePause *time.Timer

	dlMu    sync.Mutex
	dlBusy  map[string]bool
	dlTried map[string]time.Time
	dlSem   chan struct{}

	grpMu        sync.Mutex
	grpResolving map[string]bool
	syncStarted  bool
}

func NewSignal(dataDir, cacheDir string, ms *ScopedStore, ui UI) (*Signal, error) {
	level := zerolog.WarnLevel
	if os.Getenv("CHORUS_DEBUG") != "" || os.Getenv("SIGNUM_DEBUG") != "" {
		level = zerolog.DebugLevel
	}
	logger := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.TimeOnly}).
		Level(level).With().Timestamp().Logger()

	sessionPath := filepath.Join(dataDir, "signal_session.db")
	rawDB, err := sql.Open("sqlite3", "file:"+sessionPath+"?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	rawDB.SetMaxOpenConns(1)
	db, err := dbutil.NewWithDB(rawDB, "sqlite3")
	if err != nil {
		rawDB.Close()
		return nil, err
	}
	container := signalstore.NewStore(db, dbutil.ZeroLogger(logger.With().Str("db", "signalmeow").Logger()))
	if err := container.Upgrade(context.Background()); err != nil {
		rawDB.Close()
		return nil, fmt.Errorf("upgrade signal session db: %w", err)
	}

	stopCtx, stopCancel := context.WithCancel(context.Background())
	s := &Signal{
		container:    container,
		sessionDB:    rawDB,
		log:          logger,
		store:        ms,
		ui:           ui,
		mediaDir:     filepath.Join(cacheDir, "media", "sig"),
		stopCtx:      stopCtx,
		stopCancel:   stopCancel,
		typing:       map[string]typingState{},
		dlBusy:       map[string]bool{},
		dlTried:      map[string]time.Time{},
		dlSem:        make(chan struct{}, 6),
		grpResolving: map[string]bool{},
	}
	os.MkdirAll(s.mediaDir, 0o700)

	// Load existing logged-in device if present
	devices, err := container.GetAllDevices(context.Background())
	if err == nil && len(devices) > 0 && devices[0].IsDeviceLoggedIn() {
		cli := signalmeow.NewClient(devices[0], logger, s.handleEvent)
		cli.SyncContactsOnConnect = true
		s.cli = cli
	}

	go s.reapLoop()
	return s, nil
}

func (s *Signal) client() *signalmeow.Client {
	s.cliMu.RLock()
	defer s.cliMu.RUnlock()
	return s.cli
}

func (s *Signal) IsConnected() bool {
	if !s.connected.Load() {
		return false
	}
	cli := s.client()
	return cli != nil && cli.AuthedWS != nil && cli.UnauthedWS != nil && cli.IsConnected()
}

func (s *Signal) Start() {
	cli := s.client()
	if cli == nil {
		return
	}
	s.ui.LoggedIn()
	s.ui.Status("Connecting…")
	s.runClient(cli)
}

func (s *Signal) StartPairing() {
	if s.client() != nil {
		return
	}
	go s.startProvisioning()
}

func (s *Signal) startProvisioning() {
	s.ui.Status("Waiting to link Signal…")
	ctx := s.log.WithContext(s.stopCtx)
	host, _ := os.Hostname()
	deviceName := "Chorus"
	if host != "" {
		deviceName = "Chorus (" + host + ")"
	}
	ch := signalmeow.PerformProvisioning(ctx, s.container, deviceName, true)
	for resp := range ch {
		switch resp.State {
		case signalmeow.StateProvisioningURLReceived:
			s.ui.ShowQR(resp.ProvisioningURL)
			s.ui.Status("Scan QR code with Signal on your phone")
		case signalmeow.StateProvisioningDataReceived:
			if resp.ProvisioningData == nil {
				s.ui.Status("Pairing failed: empty device data")
				return
			}
			dev, err := s.container.DeviceByACI(ctx, resp.ProvisioningData.ACI)
			if err != nil || dev == nil {
				s.ui.Status("Pairing failed: could not load device")
				return
			}
			cli := signalmeow.NewClient(dev, s.log, s.handleEvent)
			cli.SyncContactsOnConnect = true
			s.cliMu.Lock()
			s.cli = cli
			s.cliMu.Unlock()
			s.ui.LoggedIn()
			s.ui.Status("Linked! Connecting and syncing…")
			s.runClient(cli)
			return
		case signalmeow.StateProvisioningError:
			if s.stopCtx.Err() != nil {
				return
			}
			msg := "Pairing error"
			if resp.Err != nil {
				msg += ": " + resp.Err.Error()
			}
			s.ui.Status(msg)
			return
		}
	}
}

func (s *Signal) runClient(cli *signalmeow.Client) {
	ctx := s.log.WithContext(s.stopCtx)
	statusChan, err := cli.StartReceiveLoops(ctx)
	if err != nil {
		s.ui.Status("Connect failed: " + err.Error())
		return
	}
	for status := range statusChan {
		switch status.Event {
		case signalmeow.SignalConnectionEventConnected:
			s.connected.Store(true)
			s.ui.Status("Connected")
			go s.onConnected(cli)
		case signalmeow.SignalConnectionEventDisconnected:
			s.connected.Store(false)
			s.ui.Status("Disconnected, reconnecting…")
		case signalmeow.SignalConnectionEventLoggedOut:
			s.connected.Store(false)
			s.ui.LoggedOut()
		case signalmeow.SignalConnectionEventError, signalmeow.SignalConnectionEventFatalError:
			s.connected.Store(false)
			if status.Err != nil {
				s.ui.Status("Connection error: " + status.Err.Error())
			}
		case signalmeow.SignalConnectionCleanShutdown:
			s.connected.Store(false)
			return
		}
	}
	s.connected.Store(false)
}

func (s *Signal) onConnected(cli *signalmeow.Client) {
	ctx := s.log.WithContext(s.stopCtx)
	if s.avatars != nil {
		s.avatars.RetryFailed()
	}

	// Load existing contacts from signalmeow's store immediately
	if contacts, err := cli.Store.RecipientStore.LoadAllContacts(ctx); err == nil {
		s.syncRecipients(contacts)
	}

	// Sync Storage Service (read-only) to populate contacts, groups, and own profile
	if cli.Store.MasterKey != nil {
		go cli.QueueStorageSync(ctx)
	}

	// One-shot linked-device history transfer (immediately after QR linking)
	s.grpMu.Lock()
	alreadyStarted := s.syncStarted
	s.syncStarted = true
	s.grpMu.Unlock()
	if !alreadyStarted && cli.Store.EphemeralBackupKey != nil && s.store.Setting("historySynced") != "1" {
		go s.syncLinkedHistory(cli)
	} else if !alreadyStarted {
		// Import any backup data that was fetched on an earlier run before completion
		go s.importBackupChats(ctx, cli)
	}
}

func (s *Signal) Stop() {
	s.connected.Store(false)
	s.stopCancel()
	if cli := s.client(); cli != nil {
		_ = cli.StopReceiveLoops()
	}
	if s.sessionDB != nil {
		_ = s.sessionDB.Close()
	}
}

// reapLoop periodically deletes expired disappearing messages and purges cached media.
func (s *Signal) reapLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.stopCtx.Done():
			return
		case now := <-t.C:
			chats, media := s.store.ReapExpired(now.Unix())
			for _, p := range media {
				if p != "" && !s.store.MediaInUse(p) {
					os.Remove(p)
				}
			}
			for _, c := range chats {
				s.ui.Changed(c)
			}
		}
	}
}

// ---- Identity & Display Names ----

func (s *Signal) ownACI() uuid.UUID {
	cli := s.client()
	if cli == nil || cli.Store == nil {
		return uuid.Nil
	}
	return cli.Store.ACI
}

func (s *Signal) ownChatID() string {
	aci := s.ownACI()
	if aci == uuid.Nil {
		return ""
	}
	return aciChatID(aci.String())
}

func (s *Signal) ownPhone() string {
	cli := s.client()
	if cli == nil || cli.Store == nil {
		return ""
	}
	return strings.TrimPrefix(cli.Store.Number, "+")
}

func (s *Signal) ownName() string {
	if own := s.ownACI(); own != uuid.Nil {
		if c, ok := s.store.Contact(own.String()); ok {
			if c.ProfileName != "" {
				return c.ProfileName
			}
			if c.Name != "" {
				return c.Name
			}
		}
	}
	return "You"
}

func (s *Signal) IsNoteToSelf(chat string) bool {
	own := s.ownChatID()
	return own != "" && chat == own
}

func (s *Signal) DisplayName(chatID string) string {
	if chatID == "" {
		return ""
	}
	if s.IsNoteToSelf(chatID) {
		return "Note to Self"
	}
	if isGroupChat(chatID) {
		if g, ok := s.store.Group(chatID); ok && g.Title != "" {
			return g.Title
		}
		if n := s.store.ChatName(chatID); n != "" {
			return n
		}
		return "Group"
	}
	aciStr := strings.TrimPrefix(chatID, "aci:")
	if c, ok := s.store.Contact(aciStr); ok {
		for _, n := range []string{c.Name, c.ProfileName, c.Username, c.Phone} {
			if n != "" {
				return n
			}
		}
	}
	if n := s.store.ChatName(chatID); n != "" {
		return n
	}
	if n := s.store.SenderName(chatID); n != "" {
		return n
	}
	if len(aciStr) > 8 {
		return aciStr[:8]
	}
	return aciStr
}

func (s *Signal) Subtitle(chatID string) string {
	if s.IsNoteToSelf(chatID) {
		return "Messages to yourself"
	}
	if isGroupChat(chatID) {
		if g, ok := s.store.Group(chatID); ok && len(g.Members) > 0 {
			return plural(len(g.Members), "member")
		}
		return "Group"
	}
	if c, ok := s.store.Contact(chatID); ok {
		if c.Username != "" {
			return "@" + strings.TrimPrefix(c.Username, "@")
		}
		if c.Phone != "" {
			return c.Phone
		}
	}
	return ""
}

func (s *Signal) Contacts() []Contact {
	all := s.store.AllContacts()
	own := s.ownACI().String()
	out := make([]Contact, 0, len(all))
	for _, c := range all {
		if c.ACI == "" {
			continue
		}
		cid := aciChatID(c.ACI)
		name := c.Name
		if name == "" {
			name = c.ProfileName
		}
		if c.ACI == own {
			name = "Note to Self"
		}
		if name == "" {
			name = c.Username
		}
		if name == "" {
			name = c.Phone
		}
		if name == "" {
			continue
		}
		out = append(out, Contact{
			JID:      cid,
			Name:     name,
			Phone:    c.Phone,
			Username: c.Username,
		})
	}
	return out
}

func (s *Signal) ContactDetails(chat string) (saved bool, profileName, phone, username string) {
	c, ok := s.store.Contact(chat)
	if !ok {
		return false, s.store.SenderName(chat), "", ""
	}
	return c.Name != "", c.ProfileName, c.Phone, c.Username
}

// SafetyNumber computes the 60-digit Signal safety number for a 1:1 contact.
func (s *Signal) SafetyNumber(chat string) string {
	cli := s.client()
	if cli == nil || cli.Store == nil || isGroupChat(chat) || s.IsNoteToSelf(chat) {
		return ""
	}
	theirUUID, err := uuid.Parse(strings.TrimPrefix(chat, "aci:"))
	if err != nil {
		return ""
	}
	theirKey, err := cli.Store.IdentityKeyStore.GetIdentityKey(context.Background(), libsignalgo.NewACIServiceID(theirUUID))
	if err != nil || theirKey == nil {
		return ""
	}
	theirKeyBytes, err := theirKey.Serialize()
	if err != nil {
		return ""
	}
	theirPub, err := libsignalgo.DeserializePublicKey(theirKeyBytes)
	if err != nil {
		return ""
	}
	ownACI := cli.Store.ACI
	fp, err := libsignalgo.NewFingerprint(
		5200,
		libsignalgo.FingerprintVersionV2,
		ownACI[:],
		cli.Store.ACIIdentityKeyPair.GetPublicKey(),
		theirUUID[:],
		theirPub,
	)
	if err != nil {
		return ""
	}
	defer fp.Destroy()
	str, err := fp.DisplayString()
	if err != nil || len(str) != 60 {
		return str
	}
	// Group into 5-digit blocks (Signal's standard display format)
	var b strings.Builder
	for i := 0; i < len(str); i += 5 {
		if i > 0 {
			if i%20 == 0 {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		b.WriteString(str[i : i+5])
	}
	return b.String()
}

// ---- Event Handling ----

func (s *Signal) handleEvent(evt events.SignalEvent) bool {
	switch e := evt.(type) {
	case *events.ChatEvent:
		s.onChatEvent(e)
	case *events.Receipt:
		s.onReceipt(e)
	case *events.ReadSelf:
		s.onReadSelf(e)
	case *events.ViewOnceOpen:
		s.onViewOnceOpen(e)
	case *events.DeleteForMe:
		s.onDeleteForMe(e)
	case *events.ContactList:
		s.syncRecipients(e.Contacts)
	case *events.IdentityChange:
		cid := aciChatID(e.ServiceID.UUID.String())
		s.ui.Status("Safety number changed for " + s.DisplayName(cid))
		s.ui.Changed(cid)
	case *events.LoggedOut:
		s.ui.LoggedOut()
	case *events.QueueEmpty:
		s.ui.Changed("")
	case *events.DecryptionError:
		s.log.Warn().Err(e.Err).Stringer("sender", e.Sender).Msg("Decryption error")
	}
	return true
}

func (s *Signal) canonicalChatID(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "aci:") || strings.HasPrefix(raw, "group:") {
		return raw
	}
	// signalmeow uses raw UUID string for 1:1 ACI chats, "PNI:<uuid>" for PNI,
	// or 44-char base64 string for Group v2 IDs.
	if u, err := uuid.Parse(strings.TrimPrefix(raw, "PNI:")); err == nil {
		return aciChatID(u.String())
	}
	return groupChatID(raw)
}

func (s *Signal) onChatEvent(e *events.ChatEvent) {
	chatID := s.canonicalChatID(e.Info.ChatID)
	if chatID == "" {
		return
	}
	switch ev := e.Event.(type) {
	case *signalpb.DataMessage:
		s.onDataMessage(chatID, e.Info, ev)
	case *signalpb.EditMessage:
		s.onEditMessage(chatID, e.Info, ev)
	case *signalpb.TypingMessage:
		s.onTypingMessage(chatID, e.Info, ev)
	}
}

func (s *Signal) onTypingMessage(chatID string, info events.MessageInfo, tm *signalpb.TypingMessage) {
	senderID := aciChatID(info.Sender.String())
	s.presMu.Lock()
	if tm.GetAction() == signalpb.TypingMessage_STARTED {
		s.typing[chatID] = typingState{sender: senderID, until: time.Now().Add(15 * time.Second)}
		time.AfterFunc(15500*time.Millisecond, func() { s.ui.PresenceChanged(chatID) })
	} else {
		delete(s.typing, chatID)
	}
	s.presMu.Unlock()
	s.ui.PresenceChanged(chatID)
}

func (s *Signal) onReceipt(e *events.Receipt) {
	if e.Content == nil || len(e.Content.Timestamp) == 0 {
		return
	}
	var status int
	switch e.Content.GetType() {
	case signalpb.ReceiptMessage_DELIVERY:
		status = StatusDelivered
	case signalpb.ReceiptMessage_READ, signalpb.ReceiptMessage_VIEWED:
		status = StatusRead
	default:
		return
	}
	chats := s.store.SetStatusBySentTS(e.Content.Timestamp, status)
	for _, c := range chats {
		s.ui.Changed(c)
	}
}

func (s *Signal) onReadSelf(e *events.ReadSelf) {
	now := time.Now().Unix()
	changed := map[string]bool{}
	for _, r := range e.Messages {
		senderUUID, _ := signalmeow.ParseStringOrBinaryUUID(r.GetSenderAci(), r.GetSenderAciBinary())
		sender := ""
		if senderUUID != uuid.Nil {
			sender = aciChatID(senderUUID.String())
		}
		if chat := s.store.MarkReadBySentTS(sender, r.GetTimestamp(), now); chat != "" {
			changed[chat] = true
		}
	}
	for c := range changed {
		s.ui.Changed(c)
	}
}

func (s *Signal) onViewOnceOpen(e *events.ViewOnceOpen) {
	if e.SyncMessage_ViewOnceOpen == nil {
		return
	}
	senderUUID, _ := signalmeow.ParseStringOrBinaryUUID(e.GetSenderAci(), e.GetSenderAciBinary())
	if senderUUID == uuid.Nil {
		return
	}
	chatID := aciChatID(senderUUID.String())
	if _, media, ok := s.store.MarkViewOnceConsumed(chatID, e.GetTimestamp()); ok {
		if media != "" && !s.store.MediaInUse(media) {
			os.Remove(media)
		}
		s.ui.Changed(chatID)
	}
}

func (s *Signal) onDeleteForMe(e *events.DeleteForMe) {
	if e.SyncMessage_DeleteForMe == nil {
		return
	}
	for _, md := range e.GetMessageDeletes() {
		chatID := s.convIDToChatID(md.GetConversation())
		if chatID == "" {
			continue
		}
		for _, am := range md.GetMessages() {
			if m, ok := s.store.MessageBySentTS(chatID, am.GetSentTimestamp(), ""); ok {
				s.store.RemoveMessage(chatID, m.ID)
				if m.Media != "" && !s.store.MediaInUse(m.Media) {
					os.Remove(m.Media)
				}
			}
		}
		s.ui.Changed(chatID)
	}
	for _, cd := range e.GetConversationDeletes() {
		chatID := s.convIDToChatID(cd.GetConversation())
		if chatID == "" {
			continue
		}
		upto := int64(e.Timestamp / 1000)
		if upto == 0 {
			upto = time.Now().Unix()
		}
		_, media := s.store.RemoveChat(chatID, upto, false)
		s.purgeMediaPaths(media)
		s.ui.ChatRemoved(chatID)
	}
}

func (s *Signal) convIDToChatID(conv *signalpb.ConversationIdentifier) string {
	if conv == nil {
		return ""
	}
	if gid := conv.GetThreadGroupId(); len(gid) > 0 {
		return groupChatID(base64.StdEncoding.EncodeToString(gid))
	}
	if sid, err := signalmeow.ParseStringOrBinaryServiceID(conv.GetThreadServiceId(), conv.GetThreadServiceIdBinary()); err == nil && !sid.IsEmpty() {
		return aciChatID(sid.UUID.String())
	}
	return ""
}

func (s *Signal) onEditMessage(chatID string, info events.MessageInfo, edit *signalpb.EditMessage) {
	dm := edit.GetDataMessage()
	if dm == nil {
		return
	}
	senderID := aciChatID(info.Sender.String())
	target, ok := s.store.MessageBySentTS(chatID, edit.GetTargetSentTimestamp(), senderID)
	if !ok {
		return
	}
	ranges := pbBodyRangesToMeta(dm.GetBodyRanges())
	editedAt := int64(dm.GetTimestamp() / 1000)
	if editedAt == 0 {
		editedAt = time.Now().Unix()
	}
	if s.store.EditMessage(chatID, target.ID, dm.GetBody(), ranges, editedAt) {
		s.ui.Changed(chatID)
	}
}

func (s *Signal) onDataMessage(chatID string, info events.MessageInfo, dm *signalpb.DataMessage) {
	ownACI := s.ownACI()
	fromMe := info.Sender == ownACI
	senderID := aciChatID(info.Sender.String())

	// Refresh group metadata if this is a group message we haven't cached yet or has a group change.
	if isGroupChat(chatID) {
		if dm.GetGroupV2() != nil && len(dm.GetGroupV2().GetGroupChange()) > 0 {
			go s.refreshGroup(chatID, dm.GetGroupV2().GetRevision())
		} else {
			s.ensureGroupCached(chatID, info.GroupRevision)
		}
	}

	// Expiration timer update
	if dm.GetFlags()&uint32(signalpb.DataMessage_EXPIRATION_TIMER_UPDATE) != 0 {
		s.store.SetExpireTimer(chatID, dm.GetExpireTimer())
		s.ui.Changed(chatID)
		return
	}
	if dm.GetFlags()&uint32(signalpb.DataMessage_PROFILE_KEY_UPDATE) != 0 && dm.GetBody() == "" && len(dm.GetAttachments()) == 0 {
		if s.avatars != nil && !fromMe {
			s.avatars.Invalidate(senderID)
		}
		return
	}

	// Sync chat's disappearing timer if set on regular messages
	if dm.ExpireTimer != nil && !isGroupChat(chatID) {
		s.store.SetExpireTimer(chatID, dm.GetExpireTimer())
	}

	// Reaction
	if r := dm.GetReaction(); r != nil {
		targetUUID, _ := signalmeow.ParseStringOrBinaryUUID(r.GetTargetAuthorAci(), r.GetTargetAuthorAciBinary())
		targetSender := ""
		if targetUUID != uuid.Nil {
			targetSender = aciChatID(targetUUID.String())
		}
		if target, ok := s.store.MessageBySentTS(chatID, r.GetTargetSentTimestamp(), targetSender); ok {
			emoji := r.GetEmoji()
			if r.GetRemove() {
				emoji = ""
			}
			if s.store.SetReaction(chatID, target.ID, senderID, emoji) {
				s.ui.Changed(chatID)
			}
		}
		return
	}

	// Remote delete
	if del := dm.GetDelete(); del != nil {
		if target, ok := s.store.MessageBySentTS(chatID, del.GetTargetSentTimestamp(), senderID); ok {
			s.store.DeleteMessage(chatID, target.ID)
			if target.Media != "" && !s.store.MediaInUse(target.Media) {
				os.Remove(target.Media)
			}
			s.ui.Changed(chatID)
		}
		return
	}

	// Admin delete
	if adel := dm.GetAdminDelete(); adel != nil {
		targetUUID, _ := signalmeow.ParseStringOrBinaryUUID("", adel.GetTargetAuthorAciBinary())
		targetSender := ""
		if targetUUID != uuid.Nil {
			targetSender = aciChatID(targetUUID.String())
		}
		if target, ok := s.store.MessageBySentTS(chatID, adel.GetTargetSentTimestamp(), targetSender); ok {
			s.store.DeleteMessage(chatID, target.ID)
			s.ui.Changed(chatID)
		}
		return
	}

	sentTS := dm.GetTimestamp()
	if sentTS == 0 {
		sentTS = info.ServerTimestamp
	}
	if sentTS == 0 {
		sentTS = uint64(time.Now().UnixMilli())
	}
	tsSec := int64(sentTS / 1000)

	text, kind, attMeta := extractSignalContent(dm)
	if text == "" && kind == "" {
		return
	}

	m := Msg{
		ID:          signalMsgID(sentTS, info.Sender.String()),
		Chat:        chatID,
		SentTS:      sentTS,
		Sender:      senderID,
		FromMe:      fromMe,
		TS:          tsSec,
		Text:        text,
		Kind:        kind,
		Forwarded:   dm.GetFlags()&uint32(signalpb.DataMessage_FORWARD) != 0,
		ExpireTimer: dm.GetExpireTimer(),
	}
	if fromMe {
		m.Status = StatusDelivered
		if m.ExpireTimer > 0 {
			m.ExpiresAt = time.Now().Unix() + int64(m.ExpireTimer)
		}
	} else {
		m.SenderName = s.DisplayName(senderID)
	}

	m.Meta.Attachment = attMeta
	m.Meta.BodyRanges = pbBodyRangesToMeta(dm.GetBodyRanges())

	// Quote
	if q := dm.GetQuote(); q != nil && q.GetId() != 0 {
		authorUUID, _ := signalmeow.ParseStringOrBinaryUUID(q.GetAuthorAci(), q.GetAuthorAciBinary())
		authorID := ""
		if authorUUID != uuid.Nil {
			authorID = aciChatID(authorUUID.String())
		}
		qID := signalMsgID(q.GetId(), authorUUID.String())
		if orig, ok := s.store.MessageBySentTS(chatID, q.GetId(), authorID); ok {
			qID = orig.ID
			if authorID == "" {
				authorID = orig.Sender
			}
		}
		m.QuoteID = qID
		m.QuoteSender = authorID
		m.QuoteText = q.GetText()
		qm := &QuoteMeta{
			TargetTS:  q.GetId(),
			AuthorACI: authorUUID.String(),
			Text:      q.GetText(),
		}
		if len(q.GetAttachments()) > 0 {
			qa := q.GetAttachments()[0]
			if m.QuoteText == "" {
				m.QuoteText = kindLabel(kindFromMime(qa.GetContentType(), false))
			}
			qm.Video = strings.HasPrefix(qa.GetContentType(), "video/")
			if qa.GetThumbnail() != nil {
				qm.Thumb = pbAttachmentToMeta(qa.GetThumbnail(), false)
			}
		}
		m.Meta.Quote = qm
	}

	// Sender-attached link preview
	if len(dm.GetPreview()) > 0 {
		pr := dm.GetPreview()[0]
		if pr.GetUrl() != "" {
			lpm := &LinkPreviewMeta{
				URL:   pr.GetUrl(),
				Title: pr.GetTitle(),
				Desc:  pr.GetDescription(),
			}
			if pr.GetImage() != nil {
				lpm.Image = pbAttachmentToMeta(pr.GetImage(), false)
			}
			m.Meta.Preview = lpm
		}
	}

	if !s.store.AddMessage(m, true) {
		return
	}

	// Background downloads for inline media, preview images, and quote thumbnails
	if !dm.GetIsViewOnce() && (kind == "image" || kind == "sticker") {
		s.AutoDownload(chatID, m.ID)
	}
	if m.Meta.Preview != nil && m.Meta.Preview.Image != nil {
		go s.downloadPreviewImage(chatID, m.ID, m.Meta.Preview.URL, m.Meta.Preview.Image)
	}
	if m.Meta.Quote != nil && m.Meta.Quote.Thumb != nil {
		go s.downloadQuoteThumb(chatID, m.ID, m.QuoteID, m.Meta.Quote.Thumb)
	}

	// Ensure contact profile is fetched if we don't know them yet
	if !fromMe {
		go s.ensureContactProfile(info.Sender)
	}

	s.ui.Changed(chatID)
	if !fromMe {
		s.presMu.Lock()
		delete(s.typing, chatID)
		s.presMu.Unlock()
		s.ui.Incoming(m)
	}
}

func extractSignalContent(dm *signalpb.DataMessage) (text, kind string, att *AttachmentMeta) {
	if dm == nil {
		return "", "", nil
	}
	body := dm.GetBody()

	// View-once media
	if dm.GetIsViewOnce() {
		if len(dm.GetAttachments()) > 0 {
			att = pbAttachmentToMeta(dm.GetAttachments()[0], true)
			return "", "viewonce", att
		}
		return "", "viewonce", &AttachmentMeta{ViewOnce: true, Consumed: true}
	}

	// Sticker
	if st := dm.GetSticker(); st != nil {
		att = &AttachmentMeta{
			PackID:    st.GetPackId(),
			PackKey:   st.GetPackKey(),
			StickerID: st.GetStickerId(),
			Mime:      "image/webp",
		}
		if st.GetData() != nil {
			a := pbAttachmentToMeta(st.GetData(), false)
			a.PackID = st.GetPackId()
			a.PackKey = st.GetPackKey()
			a.StickerID = st.GetStickerId()
			if a.Mime == "" {
				a.Mime = "image/webp"
			}
			att = a
		}
		label := "🏷 Sticker"
		if st.GetEmoji() != "" {
			label = st.GetEmoji() + " Sticker"
		}
		return label, "sticker", att
	}

	// Attachments (take primary attachment; extra attachments noted if any)
	if len(dm.GetAttachments()) > 0 {
		a := dm.GetAttachments()[0]
		att = pbAttachmentToMeta(a, false)
		voice := a.GetFlags()&uint32(signalpb.AttachmentPointer_VOICE_MESSAGE) != 0
		k := kindFromMime(a.GetContentType(), voice)
		switch k {
		case "voice":
			return fmt.Sprintf("🎤 Voice message (%ds)", int(a.GetAudioDurationSeconds())), "voice", att
		case "audio":
			if a.GetAudioDurationSeconds() > 0 {
				return fmt.Sprintf("🎵 Audio (%ds)", int(a.GetAudioDurationSeconds())), "audio", att
			}
			name := a.GetFileName()
			if name == "" {
				name = "Audio"
			}
			return "🎵 " + name, "audio", att
		case "document":
			name := a.GetFileName()
			if name == "" {
				name = "Document"
			}
			return withPrefix("📄 "+name, body), "document", att
		default:
			return body, k, att
		}
	}

	// Polls
	if pc := dm.GetPollCreate(); pc != nil {
		var b strings.Builder
		b.WriteString("📊 " + pc.GetQuestion())
		for _, o := range pc.GetOptions() {
			b.WriteString("\n   ○ " + o)
		}
		return b.String(), "", nil
	}

	// Shared contacts
	if len(dm.GetContact()) > 0 {
		c := dm.GetContact()[0]
		name := ""
		if n := c.GetName(); n != nil {
			name = strings.TrimSpace(n.GetGivenName() + " " + n.GetFamilyName())
		}
		if name == "" && len(c.GetNumber()) > 0 {
			name = c.GetNumber()[0].GetValue()
		}
		return "👤 " + name, "", nil
	}

	return body, "", nil
}

func kindFromMime(mt string, voice bool) string {
	if voice {
		return "voice"
	}
	base, _, _ := strings.Cut(strings.ToLower(mt), ";")
	switch {
	case strings.HasPrefix(base, "image/"):
		return "image"
	case strings.HasPrefix(base, "video/"):
		return "video"
	case strings.HasPrefix(base, "audio/"):
		return "audio"
	default:
		return "document"
	}
}

func pbAttachmentToMeta(a *signalpb.AttachmentPointer, viewOnce bool) *AttachmentMeta {
	if a == nil {
		return nil
	}
	return &AttachmentMeta{
		CDNNumber:   a.GetCdnNumber(),
		CDNID:       a.GetCdnId(),
		CDNKey:      a.GetCdnKey(),
		Key:         a.GetKey(),
		Digest:      a.GetDigest(),
		Size:        uint64(a.GetSize()),
		Mime:        a.GetContentType(),
		FileName:    a.GetFileName(),
		Width:       a.GetWidth(),
		Height:      a.GetHeight(),
		DurationSec: a.GetAudioDurationSeconds(),
		BlurHash:    a.GetBlurHash(),
		VoiceNote:   a.GetFlags()&uint32(signalpb.AttachmentPointer_VOICE_MESSAGE) != 0,
		ViewOnce:    viewOnce,
	}
}

func metaToPBAttachment(a *AttachmentMeta) *signalpb.AttachmentPointer {
	if a == nil {
		return nil
	}
	p := &signalpb.AttachmentPointer{
		CdnNumber:   ptr.Ptr(a.CDNNumber),
		Key:         a.Key,
		Digest:      a.Digest,
		Size:        ptr.Ptr(uint32(a.Size)),
		ContentType: ptr.Ptr(a.Mime),
	}
	if a.CDNID != 0 {
		p.AttachmentIdentifier = &signalpb.AttachmentPointer_CdnId{CdnId: a.CDNID}
	} else {
		p.AttachmentIdentifier = &signalpb.AttachmentPointer_CdnKey{CdnKey: a.CDNKey}
	}
	if a.FileName != "" {
		p.FileName = ptr.Ptr(a.FileName)
	}
	if a.Width > 0 {
		p.Width = ptr.Ptr(a.Width)
	}
	if a.Height > 0 {
		p.Height = ptr.Ptr(a.Height)
	}
	if a.VoiceNote {
		p.Flags = ptr.Ptr(uint32(signalpb.AttachmentPointer_VOICE_MESSAGE))
	}
	return p
}

func pbBodyRangesToMeta(ranges []*signalpb.BodyRange) []BodyRangeMeta {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]BodyRangeMeta, 0, len(ranges))
	for _, r := range ranges {
		bm := BodyRangeMeta{Start: r.GetStart(), Length: r.GetLength()}
		switch v := r.AssociatedValue.(type) {
		case *signalpb.BodyRange_Style_:
			switch v.Style {
			case signalpb.BodyRange_BOLD:
				bm.Style = "bold"
			case signalpb.BodyRange_ITALIC:
				bm.Style = "italic"
			case signalpb.BodyRange_STRIKETHROUGH:
				bm.Style = "strikethrough"
			case signalpb.BodyRange_MONOSPACE:
				bm.Style = "monospace"
			case signalpb.BodyRange_SPOILER:
				bm.Style = "spoiler"
			}
		case *signalpb.BodyRange_MentionAci:
			bm.MentionACI = v.MentionAci
		case *signalpb.BodyRange_MentionAciBinary:
			if len(v.MentionAciBinary) == 16 {
				bm.MentionACI = uuid.UUID(v.MentionAciBinary).String()
			}
		}
		if bm.Style != "" || bm.MentionACI != "" {
			out = append(out, bm)
		}
	}
	return out
}

func metaToPBBodyRanges(ranges []BodyRangeMeta) []*signalpb.BodyRange {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]*signalpb.BodyRange, 0, len(ranges))
	for _, r := range ranges {
		br := &signalpb.BodyRange{
			Start:  ptr.Ptr(r.Start),
			Length: ptr.Ptr(r.Length),
		}
		if r.MentionACI != "" {
			if u, err := uuid.Parse(r.MentionACI); err == nil {
				br.AssociatedValue = &signalpb.BodyRange_MentionAciBinary{MentionAciBinary: u[:]}
				out = append(out, br)
			}
			continue
		}
		switch r.Style {
		case "bold":
			br.AssociatedValue = &signalpb.BodyRange_Style_{Style: signalpb.BodyRange_BOLD}
		case "italic":
			br.AssociatedValue = &signalpb.BodyRange_Style_{Style: signalpb.BodyRange_ITALIC}
		case "strikethrough":
			br.AssociatedValue = &signalpb.BodyRange_Style_{Style: signalpb.BodyRange_STRIKETHROUGH}
		case "monospace":
			br.AssociatedValue = &signalpb.BodyRange_Style_{Style: signalpb.BodyRange_MONOSPACE}
		case "spoiler":
			br.AssociatedValue = &signalpb.BodyRange_Style_{Style: signalpb.BodyRange_SPOILER}
		default:
			continue
		}
		out = append(out, br)
	}
	return out
}

// ---- Contacts, Groups & History Sync ----

func (s *Signal) syncRecipients(recipients []*types.Recipient) {
	for _, r := range recipients {
		if r == nil || r.ACI == uuid.Nil {
			continue
		}
		name := r.ContactName
		if name == "" {
			name = r.Nickname
		}
		sc := StoredContact{
			ACI:         r.ACI.String(),
			Phone:       r.E164,
			Name:        name,
			ProfileName: r.Profile.Name,
			About:       strings.TrimSpace(r.Profile.AboutEmoji + " " + r.Profile.About),
			AvatarPath:  r.Profile.AvatarPath,
			AvatarHash:  r.ContactAvatar.Hash,
		}
		if r.PNI != uuid.Nil {
			sc.PNI = r.PNI.String()
		}
		s.store.UpsertContact(sc)
		cid := aciChatID(r.ACI.String())
		if best := sc.Name; best != "" {
			s.store.SetChatName(cid, best)
		} else if sc.ProfileName != "" {
			s.store.SetChatName(cid, sc.ProfileName)
		}
		if s.avatars != nil && len(r.ContactAvatar.Image) > 0 {
			s.avatars.SaveRaw(cid, r.ContactAvatar.Image)
		}
	}
	s.ui.Changed("*contacts")
	s.ui.Changed("")
}

func (s *Signal) ensureContactProfile(aci uuid.UUID) {
	cli := s.client()
	if cli == nil || aci == uuid.Nil || !s.IsConnected() {
		return
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 15*time.Second)
	defer cancel()
	r, err := cli.ContactByACI(ctx, aci)
	if err == nil && r != nil {
		s.syncRecipients([]*types.Recipient{r})
	}
}

func (s *Signal) ensureGroupCached(chatID string, rev uint32) {
	if g, ok := s.store.Group(chatID); ok && g.Title != "" && g.Revision >= rev {
		return
	}
	go s.refreshGroup(chatID, rev)
}

func (s *Signal) refreshGroup(chatID string, rev uint32) {
	cli := s.client()
	if cli == nil || !s.IsConnected() {
		return
	}
	gid := types.GroupIdentifier(strings.TrimPrefix(chatID, "group:"))
	s.grpMu.Lock()
	if s.grpResolving[chatID] {
		s.grpMu.Unlock()
		return
	}
	s.grpResolving[chatID] = true
	s.grpMu.Unlock()
	defer func() {
		s.grpMu.Lock()
		delete(s.grpResolving, chatID)
		s.grpMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(s.stopCtx, 20*time.Second)
	defer cancel()
	grp, _, err := cli.RetrieveGroupByID(ctx, gid, rev)
	if err != nil || grp == nil {
		return
	}
	old, _ := s.store.Group(chatID)
	members := make([]StoredGroupMember, 0, len(grp.Members))
	for _, m := range grp.Members {
		role := ""
		if m.Role == signalmeow.GroupMember_ADMINISTRATOR {
			role = "Admin"
		}
		members = append(members, StoredGroupMember{ACI: m.ACI.String(), Role: role})
	}
	sg := StoredGroup{
		ID:          string(gid),
		MasterKey:   string(grp.GroupMasterKey),
		Title:       grp.Title,
		Description: grp.Description,
		AvatarPath:  grp.AvatarPath,
		Members:     members,
		ExpireTimer: grp.DisappearingMessagesDuration,
		Revision:    grp.Revision,
	}
	s.store.UpsertGroup(sg)
	if grp.Title != "" {
		s.store.SetChatName(chatID, grp.Title)
	}
	s.store.SetExpireTimer(chatID, grp.DisappearingMessagesDuration)
	if s.avatars != nil && old.AvatarPath != grp.AvatarPath {
		s.avatars.Invalidate(chatID)
	}
	s.ui.Changed(chatID)
}

// syncLinkedHistory fetches the one-shot linked-device history archive from the
// primary phone and imports chats & messages into messages.db.
func (s *Signal) syncLinkedHistory(cli *signalmeow.Client) {
	ctx := s.log.WithContext(s.stopCtx)
	s.ui.Status("Waiting for chat history transfer from phone…")
	meta, err := cli.WaitForTransfer(ctx)
	if err != nil {
		if errors.Is(err, signalmeow.ErrTransferTimedOut) || errors.Is(err, signalmeow.ErrNoEphemeralBackupKey) {
			s.store.SetSetting("historySynced", "1")
		}
		s.ui.Status("Connected")
		return
	}
	if meta.Error != "" {
		s.store.SetSetting("historySynced", "1")
		s.ui.Status("Connected")
		return
	}
	s.ui.Status("Downloading and decrypting history transfer…")
	if err := cli.FetchAndProcessTransfer(ctx, meta); err != nil {
		s.log.Warn().Err(err).Msg("Failed to fetch/process history transfer")
		s.ui.Status("Connected")
		return
	}
	s.importBackupChats(ctx, cli)
	s.store.SetSetting("historySynced", "1")
	s.ui.Status("Connected")
}

func (s *Signal) importBackupChats(ctx context.Context, cli *signalmeow.Client) {
	chats, err := cli.Store.BackupStore.GetBackupChats(ctx)
	if err != nil || len(chats) == 0 {
		return
	}
	ownACI := cli.Store.ACI
	recipientMap := map[uint64]string{} // backup recipient ID -> aci:<uuid>

	resolveRecipient := func(rid uint64) string {
		if id, ok := recipientMap[rid]; ok {
			return id
		}
		r, err := cli.Store.BackupStore.GetBackupRecipient(ctx, rid)
		if err != nil || r == nil {
			return ""
		}
		var out string
		switch d := r.Destination.(type) {
		case *backuppb.Recipient_Self:
			out = aciChatID(ownACI.String())
		case *backuppb.Recipient_Contact:
			if len(d.Contact.GetAci()) == 16 {
				u := uuid.UUID(d.Contact.GetAci())
				out = aciChatID(u.String())
				name := strings.TrimSpace(d.Contact.GetProfileGivenName() + " " + d.Contact.GetProfileFamilyName())
				s.store.UpsertContact(StoredContact{
					ACI:         u.String(),
					ProfileName: name,
					Username:    d.Contact.GetUsername(),
				})
			}
		case *backuppb.Recipient_Group:
			if len(d.Group.GetMasterKey()) == libsignalgo.GroupMasterKeyLength {
				mk := types.SerializedGroupMasterKey(base64.StdEncoding.EncodeToString(d.Group.GetMasterKey()))
				if gid, err := cli.StoreMasterKey(ctx, mk); err == nil {
					out = groupChatID(string(gid))
					if snap := d.Group.GetSnapshot(); snap != nil {
						title := snap.GetTitle().GetTitle()
						s.store.UpsertGroup(StoredGroup{
							ID:          string(gid),
							MasterKey:   string(mk),
							Title:       title,
							Description: snap.GetDescription().GetDescriptionText(),
							ExpireTimer: snap.GetDisappearingMessagesTimer().GetDisappearingMessagesDuration(),
							Revision:    snap.GetVersion(),
						})
						if title != "" {
							s.store.SetChatName(out, title)
						}
					}
				}
			}
		}
		recipientMap[rid] = out
		return out
	}

	for _, bc := range chats {
		chatID := resolveRecipient(bc.RecipientId)
		if chatID == "" {
			continue
		}
		lastTS := int64(bc.LatestMessageID / 1000)
		if lastTS == 0 {
			lastTS = time.Now().Unix()
		}
		s.store.UpsertChat(chatID, s.DisplayName(chatID), lastTS, 0)
		if bc.GetArchived() {
			s.store.SetArchived(chatID, true)
		}
		if bc.GetPinnedOrder() > 0 {
			s.store.SetPinned(chatID, true)
		}
		if bc.GetExpirationTimerMs() > 0 {
			s.store.SetExpireTimer(chatID, uint32(bc.GetExpirationTimerMs()/1000))
		}
		items, err := cli.Store.BackupStore.GetBackupChatItems(ctx, bc.Id, time.Now().Add(time.Hour), false, 500)
		if err != nil {
			continue
		}
		for _, item := range items {
			authorID := resolveRecipient(item.AuthorId)
			fromMe := item.GetOutgoing() != nil || authorID == aciChatID(ownACI.String())
			sentTS := item.DateSent
			m := Msg{
				ID:     signalMsgID(sentTS, strings.TrimPrefix(authorID, "aci:")),
				Chat:   chatID,
				SentTS: sentTS,
				Sender: authorID,
				FromMe: fromMe,
				TS:     int64(sentTS / 1000),
				Status: StatusDelivered,
			}
			if !fromMe {
				m.SenderName = s.DisplayName(authorID)
			}
			switch it := item.Item.(type) {
			case *backuppb.ChatItem_StandardMessage:
				sm := it.StandardMessage
				if sm.GetText() != nil {
					m.Text = sm.GetText().GetBody()
					m.Meta.BodyRanges = backupBodyRangesToMeta(sm.GetText().GetBodyRanges())
				}
				if len(sm.GetAttachments()) > 0 {
					a := sm.GetAttachments()[0]
					fp := a.GetPointer()
					k := kindFromMime(fp.GetContentType(), a.GetFlag() == backuppb.MessageAttachment_VOICE_MESSAGE)
					m.Kind = k
					if k == "document" {
						name := fp.GetFileName()
						if name == "" {
							name = "Document"
						}
						m.Text = withPrefix("📄 "+name, m.Text)
					}
					if lp := fp.GetLocatorInfo(); lp != nil {
						m.Meta.Attachment = &AttachmentMeta{
							CDNNumber:     lp.GetTransitCdnNumber(),
							CDNKey:        lp.GetTransitCdnKey(),
							Key:           lp.GetKey(),
							Digest:        lp.GetEncryptedDigest(),
							PlaintextHash: lp.GetPlaintextHash(),
							Size:          uint64(lp.GetSize()),
							Mime:          fp.GetContentType(),
							FileName:      fp.GetFileName(),
							Width:         fp.GetWidth(),
							Height:        fp.GetHeight(),
							VoiceNote:     a.GetFlag() == backuppb.MessageAttachment_VOICE_MESSAGE,
						}
					}
				}
				if m.Text == "" && m.Kind == "" {
					continue
				}
			case *backuppb.ChatItem_RemoteDeletedMessage, *backuppb.ChatItem_AdminDeletedMessage:
				m.Deleted = true
			default:
				continue
			}
			s.store.AddMessage(m, false)
		}
		_ = cli.Store.BackupStore.DeleteBackupChat(ctx, bc.Id)
	}
	s.ui.Changed("")
}

func backupBodyRangesToMeta(ranges []*backuppb.BodyRange) []BodyRangeMeta {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]BodyRangeMeta, 0, len(ranges))
	for _, r := range ranges {
		bm := BodyRangeMeta{Start: r.Start, Length: r.Length}
		switch v := r.AssociatedValue.(type) {
		case *backuppb.BodyRange_Style_:
			switch v.Style {
			case backuppb.BodyRange_BOLD:
				bm.Style = "bold"
			case backuppb.BodyRange_ITALIC:
				bm.Style = "italic"
			case backuppb.BodyRange_STRIKETHROUGH:
				bm.Style = "strikethrough"
			case backuppb.BodyRange_MONOSPACE:
				bm.Style = "monospace"
			case backuppb.BodyRange_SPOILER:
				bm.Style = "spoiler"
			}
		case *backuppb.BodyRange_MentionAci:
			if len(v.MentionAci) == 16 {
				bm.MentionACI = uuid.UUID(v.MentionAci).String()
			}
		}
		if bm.Style != "" || bm.MentionACI != "" {
			out = append(out, bm)
		}
	}
	return out
}

// ---- Media & Avatars ----

func (s *Signal) FetchAvatarBytes(ctx context.Context, chatID string) (data []byte, notSet bool, err error) {
	cli := s.client()
	if cli == nil || !s.IsConnected() {
		return nil, false, errors.New("not connected")
	}
	if isGroupChat(chatID) {
		gid := types.GroupIdentifier(strings.TrimPrefix(chatID, "group:"))
		grp, _, err := cli.RetrieveGroupByID(ctx, gid, 0)
		if err != nil {
			return nil, false, err
		}
		if grp == nil || grp.AvatarPath == "" {
			return nil, true, nil
		}
		b, err := cli.DownloadGroupAvatar(ctx, grp.AvatarPath, grp.GroupMasterKey)
		return b, false, err
	}
	aci, err := uuid.Parse(strings.TrimPrefix(chatID, "aci:"))
	if err != nil {
		return nil, true, nil
	}
	prof, err := cli.RetrieveProfileByID(ctx, aci, signalmeow.DefaultProfileRefreshAfter)
	if err != nil {
		if errors.Is(err, signalmeow.ErrProfileNotFound) || errors.Is(err, signalmeow.ErrProfileUnauthorized) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if prof == nil || prof.AvatarPath == "" || prof.AvatarPath == "clear" {
		return nil, true, nil
	}
	b, err := cli.DownloadUserAvatar(ctx, prof.AvatarPath, prof.Key)
	return b, false, err
}

func (s *Signal) AutoDownload(chat, id string) {
	key := chat + "/" + id
	s.dlMu.Lock()
	if s.dlBusy[key] {
		s.dlMu.Unlock()
		return
	}
	if t, ok := s.dlTried[key]; ok && time.Since(t) < 30*time.Second {
		s.dlMu.Unlock()
		return
	}
	s.dlBusy[key] = true
	s.dlMu.Unlock()
	go func() {
		s.dlSem <- struct{}{}
		defer func() {
			<-s.dlSem
			s.dlMu.Lock()
			delete(s.dlBusy, key)
			s.dlMu.Unlock()
		}()
		if !s.IsConnected() {
			return
		}
		if p, err := s.DownloadMedia(context.Background(), chat, id); err == nil {
			s.store.SetMedia(chat, id, p)
			s.ui.Changed(chat)
		} else {
			s.dlMu.Lock()
			s.dlTried[key] = time.Now()
			s.dlMu.Unlock()
		}
	}()
}

// DownloadMedia fetches the full media of a stored message into the cache dir.
// For view-once messages it downloads to a temporary file, marks consumed, and
// sends a VIEWED receipt + ViewOnceOpen sync.
func (s *Signal) DownloadMedia(ctx context.Context, chat, id string) (string, error) {
	m, ok := s.store.Message(chat, id)
	if !ok || m.Meta.Attachment == nil {
		return "", fmt.Errorf("no media")
	}
	att := m.Meta.Attachment
	if att.ViewOnce {
		return s.downloadViewOnce(ctx, m)
	}
	path := s.mediaPath(id, att.Mime, att.FileName)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	stop := context.AfterFunc(s.stopCtx, cancel)
	defer stop()

	var data []byte
	var err error
	if att.CDNKey != "" || att.CDNID != 0 {
		ptrPB := metaToPBAttachment(att)
		data, err = signalmeow.DownloadAttachmentWithPointer(ctx, ptrPB, att.PlaintextHash, nil)
	} else if len(att.PackID) == 16 && len(att.PackKey) == 32 {
		data, err = signalmeow.DownloadStickerPackItem(ctx, att.PackID, att.PackKey, att.StickerID)
	} else {
		return "", fmt.Errorf("attachment pointer unavailable")
	}
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, data, 0o600)
}

func (s *Signal) downloadViewOnce(ctx context.Context, m Msg) (string, error) {
	att := m.Meta.Attachment
	if att == nil || att.Consumed || (att.CDNKey == "" && att.CDNID == 0) {
		return "", fmt.Errorf("view-once media already viewed")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stop := context.AfterFunc(s.stopCtx, cancel)
	defer stop()
	data, err := signalmeow.DownloadAttachmentWithPointer(ctx, metaToPBAttachment(att), att.PlaintextHash, nil)
	if err != nil {
		return "", err
	}
	if err := commitTransfer(ctx); err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "signum-viewonce-*"+extFor(att.Mime))
	if err != nil {
		return "", err
	}
	tmpPath := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmpPath)
		return "", err
	}
	f.Close()

	// Mark consumed locally and schedule removal of the temp file after viewing
	s.store.MarkViewOnceConsumed(m.Chat, m.SentTS)
	s.ui.Changed(m.Chat)
	time.AfterFunc(2*time.Minute, func() { os.Remove(tmpPath) })

	// Send VIEWED receipt (which also sends ViewOnceOpen sync to linked devices)
	if cli := s.client(); cli != nil && !m.FromMe {
		if senderUUID, err := uuid.Parse(strings.TrimPrefix(m.Sender, "aci:")); err == nil {
			go cli.SendMessage(context.Background(), libsignalgo.NewACIServiceID(senderUUID), &signalpb.Content{
				Content: &signalpb.Content_ReceiptMessage{
					ReceiptMessage: &signalpb.ReceiptMessage{
						Type:      signalpb.ReceiptMessage_VIEWED.Enum(),
						Timestamp: []uint64{m.SentTS},
					},
				},
			})
		}
	}
	return tmpPath, nil
}

func (s *Signal) downloadPreviewImage(chat, id, u string, att *AttachmentMeta) {
	ctx, cancel := context.WithTimeout(s.stopCtx, 30*time.Second)
	defer cancel()
	data, err := signalmeow.DownloadAttachmentWithPointer(ctx, metaToPBAttachment(att), att.PlaintextHash, nil)
	if err != nil || len(data) == 0 {
		return
	}
	dir := filepath.Join(filepath.Dir(s.mediaDir), "links")
	os.MkdirAll(dir, 0o700)
	h := sha1.Sum([]byte("sender:" + u))
	p := filepath.Join(dir, hex.EncodeToString(h[:])+".jpg")
	if os.WriteFile(p, data, 0o600) != nil {
		return
	}
	s.store.UpdateMeta(chat, id, func(meta *MsgMeta) {
		if meta.Preview != nil {
			meta.Preview.ImagePath = p
		}
	})
	if s.links != nil {
		if m, ok := s.store.Message(chat, id); ok && m.Meta.Preview != nil {
			if lp := senderPreviewFromMeta(u, m.Meta.Preview); lp != nil {
				s.store.SaveLinkPreview(lp)
				s.links.remember(u, lp)
			}
		}
	}
	s.ui.Changed(chat)
}

func (s *Signal) downloadQuoteThumb(chat, id, quoteID string, att *AttachmentMeta) {
	ctx, cancel := context.WithTimeout(s.stopCtx, 30*time.Second)
	defer cancel()
	data, err := signalmeow.DownloadAttachmentWithPointer(ctx, metaToPBAttachment(att), att.PlaintextHash, nil)
	if err != nil || len(data) == 0 {
		return
	}
	p := filepath.Join(s.mediaDir, safeName(quoteID)+"_thumb.jpg")
	if os.WriteFile(p, data, 0o600) != nil {
		return
	}
	s.store.UpdateMeta(chat, id, func(meta *MsgMeta) {
		if meta.Quote != nil {
			meta.Quote.ThumbPath = p
		}
	})
	s.ui.Changed(chat)
}

// QuoteThumb finds a small picture for the image or video a message quotes.
func (s *Signal) QuoteThumb(chat string, m Msg, frame func(local string) string) (path string, video bool) {
	if q, ok := s.store.Message(chat, m.QuoteID); ok {
		if q.Deleted {
			return "", false
		}
		switch {
		case q.Kind == "video":
			video = true
			if strings.HasSuffix(q.Media, "_thumb.jpg") {
				return q.Media, true
			}
			if mi, ok := s.MediaInfo(chat, q.ID); ok && mi.Local != "" {
				if p := frame(mi.Local); p != "" {
					return p, true
				}
			}
		case q.Kind == "image" || q.Kind == "sticker" || (q.Kind == "" && q.Media != ""):
			if q.Media != "" {
				return q.Media, false
			}
		default:
			return "", false
		}
	}
	if m.Meta.Quote != nil && m.Meta.Quote.ThumbPath != "" {
		if _, err := os.Stat(m.Meta.Quote.ThumbPath); err == nil {
			return m.Meta.Quote.ThumbPath, m.Meta.Quote.Video
		}
	}
	return "", video
}

// ---- Sending ----

func (s *Signal) buildQuote(chat, quoteID string) (*signalpb.DataMessage_Quote, string, string, string) {
	if quoteID == "" {
		return nil, "", "", ""
	}
	q, ok := s.store.Message(chat, quoteID)
	if !ok || q.SentTS == 0 {
		return nil, "", "", ""
	}
	authorStr := strings.TrimPrefix(q.Sender, "aci:")
	if q.FromMe {
		authorStr = s.ownACI().String()
	}
	authorUUID, err := uuid.Parse(authorStr)
	if err != nil {
		return nil, "", "", ""
	}
	qText := q.Text
	if qText == "" {
		qText = kindLabel(q.Kind)
	}
	pbq := &signalpb.DataMessage_Quote{
		Id:              ptr.Ptr(q.SentTS),
		AuthorAci:       ptr.Ptr(authorUUID.String()),
		AuthorAciBinary: authorUUID[:],
		Text:            ptr.Ptr(qText),
		Type:            signalpb.DataMessage_Quote_NORMAL.Enum(),
	}
	if len(q.Meta.BodyRanges) > 0 {
		pbq.BodyRanges = metaToPBBodyRanges(q.Meta.BodyRanges)
	}
	return pbq, q.ID, aciChatID(authorUUID.String()), qText
}

func (s *Signal) sendContent(ctx context.Context, chat string, content *signalpb.Content) error {
	cli := s.client()
	if cli == nil || !s.IsConnected() {
		return errors.New("not connected to Signal")
	}
	if isGroupChat(chat) {
		gid := types.GroupIdentifier(strings.TrimPrefix(chat, "group:"))
		_, err := cli.SendGroupMessage(ctx, gid, content)
		return err
	}
	aci, err := uuid.Parse(strings.TrimPrefix(chat, "aci:"))
	if err != nil {
		return fmt.Errorf("invalid recipient %q: %w", chat, err)
	}
	res := cli.SendMessage(ctx, libsignalgo.NewACIServiceID(aci), content)
	if !res.WasSuccessful {
		if res.Error != nil {
			return res.Error
		}
		return errors.New("failed to send message")
	}
	return nil
}

func (s *Signal) SendText(chat, rawText, quoteID string, withPreview bool) error {
	cli := s.client()
	if cli == nil {
		return errors.New("not logged in")
	}
	plain, ranges := parseComposerMarkup(rawText)
	ts := uint64(time.Now().UnixMilli())
	expire := s.store.ExpireTimer(chat)

	dm := &signalpb.DataMessage{
		Body:        ptr.Ptr(plain),
		BodyRanges:  metaToPBBodyRanges(ranges),
		Timestamp:   ptr.Ptr(ts),
		ExpireTimer: ptr.Ptr(expire),
	}

	pbQuote, qID, qSender, qText := s.buildQuote(chat, quoteID)
	if pbQuote != nil {
		dm.Quote = pbQuote
	}

	ctx, cancel := context.WithTimeout(s.stopCtx, 2*time.Minute)
	defer cancel()

	var lpMeta *LinkPreviewMeta
	if u := firstURL(plain); u != "" && withPreview && s.links != nil {
		fctx, fcancel := context.WithTimeout(ctx, 8*time.Second)
		lp := s.links.Fetch(fctx, u)
		fcancel()
		if lp != nil && !lp.empty() {
			pr := &signalpb.Preview{
				Url:         ptr.Ptr(lp.URL),
				Title:       ptr.Ptr(lp.Title),
				Description: ptr.Ptr(lp.Desc),
			}
			lpMeta = &LinkPreviewMeta{
				URL:       lp.URL,
				Title:     lp.Title,
				Desc:      lp.Desc,
				ImagePath: lp.Image,
			}
			if lp.Image != "" {
				if thumb := thumbJPEG(lp.Image); len(thumb) > 0 {
					if attPtr, err := cli.UploadAttachment(ctx, thumb); err == nil {
						attPtr.ContentType = ptr.Ptr("image/jpeg")
						pr.Image = attPtr
						lpMeta.Image = pbAttachmentToMeta(attPtr, false)
					}
				}
			}
			dm.Preview = []*signalpb.Preview{pr}
		}
	}

	if err := s.sendContent(ctx, chat, signalmeow.WrapDataMessage(dm)); err != nil {
		return err
	}
	s.StopTyping(chat)

	own := s.ownChatID()
	local := Msg{
		ID:          signalMsgID(ts, s.ownACI().String()),
		Chat:        chat,
		SentTS:      ts,
		Sender:      own,
		FromMe:      true,
		TS:          int64(ts / 1000),
		Text:        plain,
		Status:      StatusSent,
		QuoteID:     qID,
		QuoteSender: qSender,
		QuoteText:   qText,
		ExpireTimer: expire,
		Meta: MsgMeta{
			BodyRanges: ranges,
			Preview:    lpMeta,
		},
	}
	if expire > 0 {
		local.ExpiresAt = time.Now().Unix() + int64(expire)
	}
	s.store.AddMessage(local, false)
	s.store.SetArchived(chat, false)
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) SendFile(ctx context.Context, chat, path, caption, quoteID string, asFile bool) error {
	cli := s.client()
	if cli == nil {
		return errors.New("not logged in")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) > 100<<20 {
		return fmt.Errorf("file too large (max 100 MB)")
	}
	mt := attachmentMIME(path, data)
	base, _, _ := strings.Cut(mt, ";")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stop := context.AfterFunc(s.stopCtx, cancel)
	defer stop()

	attPtr, err := cli.UploadAttachment(ctx, data)
	if err != nil {
		return err
	}
	if asFile {
		base = "application/octet-stream"
	}
	attPtr.ContentType = ptr.Ptr(base)
	fname := filepath.Base(path)
	attPtr.FileName = ptr.Ptr(fname)

	plainCap, ranges := parseComposerMarkup(caption)
	ts := uint64(time.Now().UnixMilli())
	expire := s.store.ExpireTimer(chat)

	local := Msg{
		ID:          signalMsgID(ts, s.ownACI().String()),
		Chat:        chat,
		SentTS:      ts,
		Sender:      s.ownChatID(),
		FromMe:      true,
		TS:          int64(ts / 1000),
		Text:        plainCap,
		Status:      StatusSent,
		ExpireTimer: expire,
	}
	if expire > 0 {
		local.ExpiresAt = time.Now().Unix() + int64(expire)
	}

	switch attachmentKind(ProtoSig, base) {
	case "image":
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			attPtr.Width = ptr.Ptr(uint32(cfg.Width))
			attPtr.Height = ptr.Ptr(uint32(cfg.Height))
		}
		local.Kind = "image"
		local.Media = copyToCache(s.mediaDir, data, filepath.Ext(path))
	case "video":
		local.Kind = "video"
		if frame, _, wd, ht := videoThumb(s.mediaDir, path); frame != "" {
			attPtr.Width = ptr.Ptr(uint32(wd))
			attPtr.Height = ptr.Ptr(uint32(ht))
			local.Media = frame
		}
		if plainCap == "" {
			local.Text = "🎬 " + fname
		}
	case "audio":
		local.Kind = "audio"
		local.Text = "🎵 " + fname
		local.Media = copyToCache(s.mediaDir, data, filepath.Ext(path))
	default:
		local.Kind = "document"
		local.Text = withPrefix("📄 "+fname, plainCap)
		local.Media = s.mediaPath(local.ID, base, fname)
		_ = os.WriteFile(local.Media, data, 0o600)
	}

	dm := &signalpb.DataMessage{
		Timestamp:   ptr.Ptr(ts),
		Attachments: []*signalpb.AttachmentPointer{attPtr},
		ExpireTimer: ptr.Ptr(expire),
	}
	if plainCap != "" {
		dm.Body = ptr.Ptr(plainCap)
		dm.BodyRanges = metaToPBBodyRanges(ranges)
	}
	pbQuote, qID, qSender, qText := s.buildQuote(chat, quoteID)
	if pbQuote != nil {
		dm.Quote = pbQuote
		local.QuoteID, local.QuoteSender, local.QuoteText = qID, qSender, qText
	}
	local.Meta = MsgMeta{
		Attachment: pbAttachmentToMeta(attPtr, false),
		BodyRanges: ranges,
	}

	if err := commitTransfer(ctx); err != nil {
		return err
	}
	if err := s.sendContent(ctx, chat, signalmeow.WrapDataMessage(dm)); err != nil {
		return err
	}
	s.StopTyping(chat)
	s.store.AddMessage(local, false)
	s.store.SetArchived(chat, false)
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) React(chat, id, emoji string) error {
	m, ok := s.store.Message(chat, id)
	if !ok || m.SentTS == 0 {
		return fmt.Errorf("message not found")
	}
	own := s.ownChatID()
	remove := false
	if m.Reactions[own] == emoji {
		emoji = m.Reactions[own]
		remove = true
	}
	targetAuthorStr := strings.TrimPrefix(m.Sender, "aci:")
	if m.FromMe {
		targetAuthorStr = s.ownACI().String()
	}
	targetUUID, err := uuid.Parse(targetAuthorStr)
	if err != nil {
		return fmt.Errorf("unknown target author")
	}
	ts := uint64(time.Now().UnixMilli())
	dm := &signalpb.DataMessage{
		Timestamp: ptr.Ptr(ts),
		Reaction: &signalpb.DataMessage_Reaction{
			Emoji:                 ptr.Ptr(emoji),
			Remove:                ptr.Ptr(remove),
			TargetAuthorAci:       ptr.Ptr(targetUUID.String()),
			TargetAuthorAciBinary: targetUUID[:],
			TargetSentTimestamp:   ptr.Ptr(m.SentTS),
		},
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 30*time.Second)
	defer cancel()
	if err := s.sendContent(ctx, chat, signalmeow.WrapDataMessage(dm)); err != nil {
		return err
	}
	storedEmoji := emoji
	if remove {
		storedEmoji = ""
	}
	s.store.SetReaction(chat, id, own, storedEmoji)
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) Edit(chat, id, rawText string) error {
	m, ok := s.store.Message(chat, id)
	if !ok || m.SentTS == 0 {
		return fmt.Errorf("message not found")
	}
	plain, ranges := parseComposerMarkup(rawText)
	ts := uint64(time.Now().UnixMilli())
	dm := &signalpb.DataMessage{
		Body:        ptr.Ptr(plain),
		BodyRanges:  metaToPBBodyRanges(ranges),
		Timestamp:   ptr.Ptr(ts),
		ExpireTimer: ptr.Ptr(s.store.ExpireTimer(chat)),
	}
	editMsg := &signalpb.EditMessage{
		TargetSentTimestamp: ptr.Ptr(m.SentTS),
		DataMessage:         dm,
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 30*time.Second)
	defer cancel()
	if err := s.sendContent(ctx, chat, signalmeow.WrapEditMessage(editMsg)); err != nil {
		return err
	}
	s.store.EditMessage(chat, id, plain, ranges, int64(ts/1000))
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) Revoke(chat, id string) error {
	m, ok := s.store.Message(chat, id)
	if !ok || m.SentTS == 0 {
		return fmt.Errorf("message not found")
	}
	ts := uint64(time.Now().UnixMilli())
	dm := &signalpb.DataMessage{
		Timestamp: ptr.Ptr(ts),
		Delete: &signalpb.DataMessage_Delete{
			TargetSentTimestamp: ptr.Ptr(m.SentTS),
		},
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 30*time.Second)
	defer cancel()
	if err := s.sendContent(ctx, chat, signalmeow.WrapDataMessage(dm)); err != nil {
		return err
	}
	s.store.DeleteMessage(chat, id)
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) Forward(srcChat, id string, dsts []string) error {
	src, ok := s.store.Message(srcChat, id)
	if !ok {
		return fmt.Errorf("message not found")
	}
	var mediaPath string
	if src.Meta.Attachment != nil && !src.Meta.Attachment.ViewOnce {
		var err error
		mediaPath, err = s.DownloadMedia(context.Background(), srcChat, id)
		if err != nil {
			return fmt.Errorf("download media to forward: %w", err)
		}
	}
	var firstErr error
	for _, dst := range dsts {
		var err error
		if mediaPath != "" {
			cap := src.Text
			if src.Kind == "document" {
				if _, after, ok := strings.Cut(cap, "\n"); ok {
					cap = after
				} else {
					cap = ""
				}
			}
			err = s.SendFile(context.Background(), dst, mediaPath, cap, "", false)
		} else {
			err = s.SendText(dst, src.Text, "", false)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// SetExpireTimer updates the disappearing messages timer (seconds, 0 = off)
// for a 1:1 chat or Group v2 chat.
func (s *Signal) SetExpireTimer(chat string, seconds uint32) error {
	cli := s.client()
	if cli == nil || !s.IsConnected() {
		return errors.New("not connected to Signal")
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 30*time.Second)
	defer cancel()

	if isGroupChat(chat) {
		gid := types.GroupIdentifier(strings.TrimPrefix(chat, "group:"))
		_, err := cli.UpdateGroup(ctx, &signalmeow.GroupChange{
			ModifyDisappearingMessagesDuration: ptr.Ptr(seconds),
		}, gid)
		if err != nil {
			return err
		}
	} else {
		ts := uint64(time.Now().UnixMilli())
		dm := &signalpb.DataMessage{
			Timestamp:   ptr.Ptr(ts),
			Flags:       ptr.Ptr(uint32(signalpb.DataMessage_EXPIRATION_TIMER_UPDATE)),
			ExpireTimer: ptr.Ptr(seconds),
		}
		if err := s.sendContent(ctx, chat, signalmeow.WrapDataMessage(dm)); err != nil {
			return err
		}
	}
	s.store.SetExpireTimer(chat, seconds)
	s.ui.Changed(chat)
	return nil
}

// ---- Info & Groups ----

func (s *Signal) Info(chat string) (ChatInfo, error) {
	var out ChatInfo
	cli := s.client()
	if isGroupChat(chat) {
		gid := types.GroupIdentifier(strings.TrimPrefix(chat, "group:"))
		if cli != nil && s.IsConnected() {
			ctx, cancel := context.WithTimeout(s.stopCtx, 20*time.Second)
			grp, _, err := cli.RetrieveGroupByID(ctx, gid, 0)
			cancel()
			if err == nil && grp != nil {
				out.About = grp.Description
				for _, m := range grp.Members {
					role := ""
					if m.Role == signalmeow.GroupMember_ADMINISTRATOR {
						role = "Admin"
					}
					out.Participants = append(out.Participants, Participant{
						JID:   aciChatID(m.ACI.String()),
						Admin: role,
					})
				}
				return out, nil
			}
		}
		if g, ok := s.store.Group(chat); ok {
			out.About = g.Description
			for _, m := range g.Members {
				out.Participants = append(out.Participants, Participant{JID: aciChatID(m.ACI), Admin: m.Role})
			}
			return out, nil
		}
		return out, errors.New("group info unavailable")
	}

	aci, err := uuid.Parse(strings.TrimPrefix(chat, "aci:"))
	if err != nil {
		return out, err
	}
	if cli != nil && s.IsConnected() {
		ctx, cancel := context.WithTimeout(s.stopCtx, 15*time.Second)
		r, err := cli.ContactByACI(ctx, aci)
		cancel()
		if err == nil && r != nil {
			s.syncRecipients([]*types.Recipient{r})
			out.About = strings.TrimSpace(r.Profile.AboutEmoji + " " + r.Profile.About)
		}
	}
	if out.About == "" {
		if c, ok := s.store.Contact(chat); ok {
			out.About = c.About
		}
	}
	if sn := s.SafetyNumber(chat); sn != "" {
		out.Details = append(out.Details, infoDetail{Label: "Safety number", Value: sn})
	}
	return out, nil
}

func (s *Signal) GroupsInCommon(chat string) ([]CommonGroup, error) {
	if isGroupChat(chat) {
		return nil, nil
	}
	target := strings.ToLower(strings.TrimPrefix(chat, "aci:"))
	var out []CommonGroup
	for _, g := range s.store.AllGroups() {
		for _, m := range g.Members {
			if strings.ToLower(m.ACI) == target {
				out = append(out, CommonGroup{JID: groupChatID(g.ID), Members: len(g.Members)})
				break
			}
		}
	}
	return out, nil
}

// ---- Typing, Receipts & Chat State ----

func (s *Signal) PresenceText(chat string) (text string, typing bool) {
	s.presMu.Lock()
	t, isTyping := s.typing[chat]
	s.presMu.Unlock()
	if isTyping && time.Now().Before(t.until) {
		if isGroupChat(chat) {
			name := s.DisplayName(t.sender)
			if f := strings.Fields(name); len(f) > 0 {
				name = f[0]
			}
			return name + " is typing…", true
		}
		return "typing…", true
	}
	return "", false
}

func (s *Signal) Typing(chat string) {
	if !s.IsConnected() || s.IsNoteToSelf(chat) {
		return
	}
	s.typeMu.Lock()
	defer s.typeMu.Unlock()
	if s.typeChat != chat || time.Since(s.typeSent) > 10*time.Second {
		s.typeChat, s.typeSent = chat, time.Now()
		go s.sendTyping(chat, true)
	}
	if s.typePause != nil {
		s.typePause.Stop()
	}
	s.typePause = time.AfterFunc(12*time.Second, func() { s.StopTyping(chat) })
}

func (s *Signal) StopTyping(chat string) {
	s.typeMu.Lock()
	if s.typeChat != chat {
		s.typeMu.Unlock()
		return
	}
	s.typeChat = ""
	if s.typePause != nil {
		s.typePause.Stop()
	}
	s.typeMu.Unlock()
	go s.sendTyping(chat, false)
}

func (s *Signal) sendTyping(chat string, started bool) {
	if !s.IsConnected() || s.IsNoteToSelf(chat) {
		return
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 10*time.Second)
	defer cancel()
	_ = s.sendContent(ctx, chat, signalmeow.TypingMessage(started))
}

func (s *Signal) MarkRead(chat string) {
	unread := s.store.TakeUnread(chat)
	if len(unread) == 0 || !s.IsConnected() {
		return
	}
	cli := s.client()
	if cli == nil {
		return
	}
	bySender := map[string][]uint64{}
	for _, m := range unread {
		if m.SentTS > 0 {
			bySender[m.Sender] = append(bySender[m.Sender], m.SentTS)
		}
	}
	go func() {
		for sender, timestamps := range bySender {
			senderUUID, err := uuid.Parse(strings.TrimPrefix(sender, "aci:"))
			if err != nil {
				continue
			}
			ctx, cancel := context.WithTimeout(s.stopCtx, 15*time.Second)
			cli.SendMessage(ctx, libsignalgo.NewACIServiceID(senderUUID), signalmeow.ReadReceptMessageForTimestamps(timestamps))
			cancel()
		}
	}()
}

// Local chat state (Storage Service is treated as read-only for safety)

func (s *Signal) SetPinned(chat string, pin bool) error {
	s.store.SetPinned(chat, pin)
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) SetArchived(chat string, archive bool) error {
	s.store.SetArchived(chat, archive)
	if archive {
		s.store.SetPinned(chat, false)
	}
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) SetMuted(chat string, d time.Duration) error {
	until := int64(0)
	switch {
	case d < 0:
		until = -1
	case d > 0:
		until = time.Now().Add(d).Unix()
	}
	s.store.SetMuted(chat, until)
	s.ui.Changed(chat)
	return nil
}

func (s *Signal) DeleteChat(chat string) error {
	upto := time.Now().Unix()
	if last, ok := s.store.LastMessage(chat); ok && last.TS > upto {
		upto = last.TS
	}
	_, media := s.store.RemoveChat(chat, upto, false)
	s.purgeMediaPaths(media)
	s.ui.ChatRemoved(chat)
	return nil
}

// CheckContact resolves a Signal phone number (via CDSI) or Signal username
// (e.g. "alice.01" or "https://signal.me/#eu/...") to a canonical chat ID.
func (s *Signal) CheckContact(input string) (string, error) {
	cli := s.client()
	if cli == nil || !s.IsConnected() {
		return "", errors.New("not connected to Signal")
	}
	ctx, cancel := context.WithTimeout(s.stopCtx, 25*time.Second)
	defer cancel()

	// Username or signal.me link
	if uname, ok := signalUsername(input); ok {
		if strings.HasPrefix(uname, signalmeow.SignalUserLinkPrefix) {
			resolved, err := cli.ResolveUsernameLink(ctx, uname)
			if err != nil {
				return "", err
			}
			if resolved == "" {
				return "", fmt.Errorf("Signal username link not found")
			}
			uname = resolved
		}
		sid, err := cli.ResolveUsername(ctx, uname)
		if err != nil {
			return "", err
		}
		if sid.IsEmpty() || sid.UUID == uuid.Nil {
			return "", fmt.Errorf("@%s was not found on Signal", uname)
		}
		s.store.UpsertContact(StoredContact{ACI: sid.UUID.String(), Username: uname})
		cid := aciChatID(sid.UUID.String())
		go s.ensureContactProfile(sid.UUID)
		return cid, nil
	}

	// Phone number via CDSI
	digits := normalizeNumber(input, s.ownPhone())
	if digits == "" {
		return "", fmt.Errorf("enter a valid phone number or Signal username (e.g. alice.01)")
	}
	num, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return "", err
	}
	resp, err := cli.LookupPhone(ctx, num)
	if err != nil {
		return "", err
	}
	entry, ok := resp[num]
	if !ok || (entry.ACI == uuid.Nil && entry.PNI == uuid.Nil) {
		return "", fmt.Errorf("+%s is not registered on Signal", digits)
	}
	id := entry.ACI
	if id == uuid.Nil {
		id = entry.PNI
	}
	s.store.UpsertContact(StoredContact{
		ACI:   id.String(),
		PNI:   entry.PNI.String(),
		Phone: "+" + digits,
	})
	cid := aciChatID(id.String())
	if entry.ACI != uuid.Nil {
		go s.ensureContactProfile(entry.ACI)
	}
	return cid, nil
}

// ---- Helpers ----

func (s *Signal) purgeMediaPaths(paths []string) {
	if len(paths) == 0 {
		return
	}
	go func() {
		for _, p := range paths {
			if p != "" && !s.store.MediaInUse(p) {
				os.Remove(p)
			}
		}
	}()
}

func formatExpireTimer(seconds uint32) string {
	if seconds == 0 {
		return ""
	}
	switch {
	case seconds%(7*86400) == 0:
		w := seconds / (7 * 86400)
		return fmt.Sprintf("%dw", w)
	case seconds%86400 == 0:
		return fmt.Sprintf("%dd", seconds/86400)
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
