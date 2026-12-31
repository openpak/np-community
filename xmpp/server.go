package xmpp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"openpak/np-common/ticket"
	"openpak/np-community/community"
)

type pendingSignalKey struct {
	fromAcct string
	toAcct   string
	id       string
}

const (
	pendingSignalTTL = 60 * time.Second
	pendingSignalMax = 4096
)

type Server struct {
	Service           *community.Service
	Log               *slog.Logger
	PollInterval      time.Duration
	KeepAliveInterval time.Duration
	// ShareRoom optionally reports whether two accounts currently share an active matchmaking room/session.
	ShareRoom func(ctx context.Context, accountA, accountB string) bool
	mu        sync.Mutex
	bridge    bridgeState
	clients   map[*client]struct{}
	pending   map[pendingSignalKey]time.Time
	locks     accountLocks
}
type client struct {
	s                *Server
	conn             net.Conn
	writeMu          sync.Mutex
	stateMu          sync.Mutex
	id               ticket.Identity
	jid              string
	bound, available bool
	session          string
	lease            int32
	presence         []node
	snapshot         map[string]string
	roster           map[string]community.Friend
}

func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.mu.Lock()
	if s.Log == nil {
		s.Log = slog.Default()
	}
	s.mu.Unlock()
	if s.KeepAliveInterval == 0 {
		s.KeepAliveInterval = 20 * time.Second
	}
	if s.PollInterval == 0 {
		s.PollInterval = 10 * time.Second
	}
	s.mu.Lock()
	s.clients = map[*client]struct{}{}
	s.mu.Unlock()
	go func() {
		<-ctx.Done()
		ln.Close()
		s.mu.Lock()
		for c := range s.clients {
			c.conn.Close()
		}
		s.mu.Unlock()
	}()
	for {
		conn, e := ln.Accept()
		if e != nil {
			if ctx.Err() != nil {
				return nil
			}
			return e
		}
		c := &client{s: s, conn: conn, snapshot: map[string]string{}, roster: map[string]community.Friend{}}
		s.mu.Lock()
		if len(s.clients) >= 1024 {
			s.mu.Unlock()
			conn.Close()
			continue
		}
		s.clients[c] = struct{}{}
		s.mu.Unlock()
		go c.run(ctx)
	}
}

// Disconnect closes every stream signed in as the account and returns how
// many there were. Each stream's own teardown expires its presence lease.
func (s *Server) Disconnect(account string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for c := range s.clients {
		c.stateMu.Lock()
		mine := c.id.AccountID == account
		c.stateMu.Unlock()
		if mine && account != "" {
			c.conn.Close()
			n++
		}
	}
	return n
}

func (c *client) send(text string) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, e := fmt.Fprint(c.conn, text)
	return e
}
func (c *client) run(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer c.conn.Close()
	defer func() { c.expire(); c.s.mu.Lock(); delete(c.s.clients, c); c.s.mu.Unlock() }()
	c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	idle := &idleReader{Conn: c.conn, timeout: 30 * time.Second}
	reader := bufio.NewReaderSize(idle, 16384)
	quota := &quotaReader{r: reader}
	quota.reset()
	d := xml.NewDecoder(quota)
	if _, e := streamStart(d); e != nil {
		return
	}
	if c.send(`<?xml version="1.0"?><stream:stream xmlns="jabber:client" xmlns:stream="http://etherx.jabber.org/streams" id="openpak" version="1.0"><stream:features><mechanisms xmlns="`+saslNS+`"><mechanism>I5R-TICKET-AUTH</mechanism></mechanisms></stream:features>`) != nil {
		return
	}
	n, e := nextNode(d)
	if e != nil {
		return
	}
	if n.Name.Space != saslNS || n.Name.Local != "auth" || n.attr("mechanism") != "I5R-TICKET-AUTH" {
		c.authFailure()
		return
	}
	raw, e := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(n.Text), ""))
	if e != nil {
		c.authFailure()
		return
	}
	id, e := c.s.Service.Verify(ctx, raw)
	if e != nil {
		c.authFailure()
		return
	}
	c.stateMu.Lock()
	c.id = id
	c.stateMu.Unlock()
	if c.send(`<success xmlns="`+saslNS+`"/>`) != nil {
		return
	}
	quota.reset()
	d = xml.NewDecoder(quota)
	opening, e := streamStart(d)
	if e != nil {
		return
	}
	domain := ""
	for _, a := range opening.Attr {
		if a.Name.Local == "to" {
			domain = a.Value
		}
	}
	// The firmware derives the stream domain from profile/ticket metadata. Accept
	// only a bounded PlayStation domain, and never use it as a lookup authority.
	if len(domain) > 128 || !strings.HasSuffix(domain, ".playstation.net") {
		return
	}
	c.stateMu.Lock()
	c.jid = id.OnlineID + "@" + domain + "/ps3"
	c.stateMu.Unlock()
	if c.send(`<stream:stream xmlns="jabber:client" xmlns:stream="http://etherx.jabber.org/streams" from=`+attr(domain)+` id="openpak-session" version="1.0"><stream:features><bind xmlns="`+bindNS+`"/><session xmlns="`+sessionNS+`"/></stream:features>`) != nil {
		return
	}
	go c.maintain(ctx)
	c.s.Log.Info("NP stream authenticated", "account", id.AccountID, "online_id", id.OnlineID)
	// Incoming whitespace is activity too: XML may wait indefinitely for a stanza.
	idle.timeout = 15 * time.Minute
	c.conn.SetReadDeadline(time.Time{})
	for {
		quota.reset()
		n, e = nextNode(d)
		if e != nil {
			c.s.Log.Info("NP stream read ended", "online_id", c.id.OnlineID, "error", e)
			return
		}
		if time.Now().UnixMilli() >= id.Expires {
			return
		}
		if e = c.handle(ctx, n); e != nil {
			if !errors.Is(e, net.ErrClosed) {
				c.s.Log.Info("NP stream ended", "online_id", id.OnlineID, "error", e)
			}
			return
		}
	}
}

// Refresh the deadline on socket reads rather than complete XML stanzas, since
// firmware can send only whitespace keepalives for an otherwise healthy session.
type idleReader struct {
	net.Conn
	timeout time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	timeout := r.timeout
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	r.SetReadDeadline(time.Now().Add(timeout))
	return r.Conn.Read(p)
}
func (c *client) authFailure() { c.send(`<failure xmlns="` + saslNS + `"><not-authorized/></failure>`) }

var signalingDomainPattern = regexp.MustCompile(`^[a-z]{2}\.[a-z]{2}\.np\.playstation\.net$`)

// signalingJID returns the console's NpId-option JID (<online>@<cc>.np.np.playstation.net/<res>).
// Firmware 4.93 opens its RT stream to <cc>.<cc>.np.playstation.net, while its own global NpId
// carries options <cc>np<res> (matching2-protocol.md §41-§42). Stamping the stream domain into
// forwarded signaling from= breaks simultaneous open between consoles because the peer's
// activated connection keys on <cc>np<res>.
func (c *client) signalingJID() string {
	c.stateMu.Lock()
	jid, online, country := c.jid, c.id.OnlineID, c.id.Country
	c.stateMu.Unlock()
	bare, res, hasRes := strings.Cut(jid, "/")
	if !hasRes || res == "" {
		res = "ps3"
	}
	user, streamDomain, hasDom := strings.Cut(bare, "@")
	if online == "" {
		online = user
	}
	cc := strings.ToLower(strings.TrimSpace(country))
	if len(cc) == 2 && cc[0] >= 'a' && cc[0] <= 'z' && cc[1] >= 'a' && cc[1] <= 'z' {
		return online + "@" + cc + ".np.np.playstation.net/" + res
	}
	if hasDom && signalingDomainPattern.MatchString(streamDomain) && streamDomain[0:2] == streamDomain[3:5] {
		return online + "@" + streamDomain[0:2] + ".np.np.playstation.net/" + res
	}
	if jid != "" {
		return jid
	}
	return online + "@" + community.Country(country) + ".np.np.playstation.net/" + res
}

// signalingFrom chooses the authenticated from= JID for a forwarded signaling stanza.
// Real consoles omit from= on outgoing sets/results and receive their NpId-option JID.
// A client that explicitly supplies a self-owned from= matching its bound stream JID
// (e.g. headless relays whose Matching2 login 0x0b uses <cc><cc>ps3) keeps it; spoofed
// identities or foreign domains are always replaced with the NpId-option JID.
func (c *client) signalingFrom(supplied string) string {
	optJID := c.signalingJID()
	if supplied == "" || supplied == optJID {
		return optJID
	}
	c.stateMu.Lock()
	streamJID := c.jid
	c.stateMu.Unlock()
	if supplied == streamJID {
		if bare, _, ok := strings.Cut(supplied, "/"); ok {
			if _, dom, ok := strings.Cut(bare, "@"); ok && signalingDomainPattern.MatchString(dom) {
				return supplied
			}
		}
	}
	return optJID
}

func (s *Server) log() *slog.Logger {
	s.mu.Lock()
	l := s.Log
	s.mu.Unlock()
	if l != nil {
		return l
	}
	return slog.Default()
}

func (s *Server) recordPendingSignal(fromAcct, toAcct, id string) {
	if fromAcct == "" || toAcct == "" || id == "" {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = map[pendingSignalKey]time.Time{}
	}
	for k, exp := range s.pending {
		if !now.Before(exp) {
			delete(s.pending, k)
		}
	}
	if len(s.pending) >= pendingSignalMax {
		// Evict the earliest-expiring entry to keep pending signaling bounded.
		var oldest pendingSignalKey
		var oldestExp time.Time
		first := true
		for k, exp := range s.pending {
			if first || exp.Before(oldestExp) {
				oldest, oldestExp, first = k, exp, false
			}
		}
		if !first {
			delete(s.pending, oldest)
		}
	}
	s.pending[pendingSignalKey{fromAcct: fromAcct, toAcct: toAcct, id: id}] = now.Add(pendingSignalTTL)
}

func (s *Server) consumePendingSignal(origFromAcct, origToAcct, id string) bool {
	if origFromAcct == "" || origToAcct == "" || id == "" {
		return false
	}
	now := time.Now()
	key := pendingSignalKey{fromAcct: origFromAcct, toAcct: origToAcct, id: id}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.pending[key]
	if !ok {
		return false
	}
	delete(s.pending, key)
	return now.Before(exp)
}

func (c *client) hasRosterFriend(account string) bool {
	c.stateMu.Lock()
	_, ok := c.roster[account]
	c.stateMu.Unlock()
	return ok
}

func (c *client) canSignalPeer(peer *client, kind, id string) bool {
	c.stateMu.Lock()
	senderAcct := c.id.AccountID
	c.stateMu.Unlock()
	peer.stateMu.Lock()
	peerAcct := peer.id.AccountID
	peer.stateMu.Unlock()
	if senderAcct == "" || peerAcct == "" {
		return false
	}
	// If this is a reply (result/error) to a live pending signaling IQ originally sent by peer to c, authorize and consume it.
	if (kind == "result" || kind == "error") && c.s.consumePendingSignal(peerAcct, senderAcct, id) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Check active shared room/session when tracked.
	if c.s.ShareRoom != nil && c.s.ShareRoom(ctx, senderAcct, peerAcct) {
		return true
	}
	// Check canonical friendship + interaction permission via Core when available; otherwise fall back to cached roster.
	if c.s.Service != nil && c.s.Service.Core != nil {
		friends, err := c.s.Service.Core.Friends(ctx, senderAcct)
		if err != nil {
			return false
		}
		isFriend := false
		for _, f := range friends {
			if f.AccountId == peerAcct {
				isFriend = true
				break
			}
		}
		if !isFriend {
			return false
		}
		allowed, err := c.s.Service.Core.CanInteract(ctx, senderAcct, peerAcct)
		return err == nil && allowed
	}
	return c.hasRosterFriend(peerAcct) || peer.hasRosterFriend(senderAcct)
}

func (c *client) signalingError(n node, condition string) error {
	fromAttr := ""
	if to := n.attr("to"); to != "" {
		fromAttr = ` from=` + attr(to)
	}
	return c.send(`<iq type="error"` + fromAttr + ` id=` + attr(n.attr("id")) + `><error type="cancel"><` + condition + ` xmlns="` + stanzaNS + `"/></error></iq>`)
}

// forwardSignaling routes an NP signaling stanza (netinfo/udpp2p, any iq type including result/error)
// to the connected client it is addressed to, restricted to authorized peers (friends on the roster,
// peers sharing an active room/session, or replies to a live pending signaling IQ).
func (c *client) forwardSignaling(n node) bool {
	to := n.attr("to")
	// Bare result/error acks (real firmware acks udpp2p offers without a query child) route like queries.
	kind := n.attr("type")
	if to == "" || (kind != "result" && kind != "error" && n.child(netinfoNS, "query") == nil && n.child(udpp2pNS, "query") == nil) {
		return false
	}
	c.s.mu.Lock()
	var peer *client
	for o := range c.s.clients {
		if o == c {
			continue
		}
		o.stateMu.Lock()
		bound, jid, online := o.bound, o.jid, o.id.OnlineID
		o.stateMu.Unlock()
		if !bound {
			continue
		}
		bare := strings.SplitN(jid, "/", 2)[0]
		if to == jid || to == bare || to == online || strings.HasPrefix(to, online+"@") {
			peer = o
			break
		}
	}
	c.s.mu.Unlock()
	if peer == nil {
		return c.s.recordSignal(c, n, to) // toward a bridged host (bridge.go): kept and logged in full, not answered; any other stanza falls through
	}
	iqID := n.attr("id")
	if !c.canSignalPeer(peer, kind, iqID) {
		c.s.log().Info("NP signaling rejected: unauthorized peer", "from", c.id.OnlineID, "to", to, "type", kind)
		if kind != "error" {
			_ = c.signalingError(n, "forbidden")
		}
		return true
	}
	from := c.signalingFrom(n.attr("from"))
	out := n
	out.Attrs = append([]xml.Attr(nil), n.Attrs...)
	found := false
	for i, a := range out.Attrs {
		if a.Name.Local == "from" {
			out.Attrs[i].Value, found = from, true
		}
	}
	if !found {
		out.Attrs = append(out.Attrs, xml.Attr{Name: xml.Name{Local: "from"}, Value: from})
	}
	if err := peer.send(encoded(out)); err != nil {
		c.s.log().Info("NP signaling forward failed", "from", from, "to", to, "error", err)
		if kind != "error" {
			_ = c.signalingError(n, "recipient-unavailable")
		}
		return true
	}
	if kind == "get" || kind == "set" {
		c.stateMu.Lock()
		senderAcct := c.id.AccountID
		c.stateMu.Unlock()
		peer.stateMu.Lock()
		peerAcct := peer.id.AccountID
		peer.stateMu.Unlock()
		c.s.recordPendingSignal(senderAcct, peerAcct, iqID)
	}
	c.s.log().Info("NP signaling forwarded", "from", from, "to", to, "type", kind)
	return true
}

func (c *client) iq(n node, body string) error {
	return c.send(`<iq type="result" id=` + attr(n.attr("id")) + `>` + body + `</iq>`)
}
func (c *client) iqError(n node, condition string) error {
	return c.send(`<iq type="error" id=` + attr(n.attr("id")) + `><error type="cancel"><` + condition + ` xmlns="` + stanzaNS + `"/></error></iq>`)
}
func (c *client) handle(ctx context.Context, n node) error {
	if n.Name.Space != clientNS && n.Name.Space != "" {
		return fmt.Errorf("invalid stanza namespace")
	}
	switch n.Name.Local {
	case "iq":
		kind := n.attr("type")
		if c.bound && c.forwardSignaling(n) {
			return nil
		}
		if kind == "result" || kind == "error" {
			return nil
		}
		if len(n.attr("id")) > 256 {
			return fmt.Errorf("invalid IQ id")
		}
		if bind := n.child(bindNS, "bind"); bind != nil {
			if kind != "set" || c.bound {
				return c.iqError(n, "not-allowed")
			}
			resource := "ps3"
			if r := bind.child(bindNS, "resource"); r != nil && r.Text != "" {
				resource = r.Text
			}
			if len(resource) > 4 || strings.ContainsAny(resource, "/@\x00") {
				return c.iqError(n, "bad-request")
			}
			c.stateMu.Lock()
			c.jid = strings.SplitN(c.jid, "/", 2)[0] + "/" + resource
			c.bound = true
			boundJID := c.jid
			c.stateMu.Unlock()
			return c.iq(n, `<bind xmlns="`+bindNS+`"><jid>`+escaped(boundJID)+`</jid></bind>`)
		}
		if !c.bound {
			return c.iqError(n, "not-authorized")
		}
		if n.child(sessionNS, "session") != nil {
			return c.iq(n, "")
		}
		if query := n.child(rosterNS, "query"); query != nil {
			if kind == "set" {
				for _, item := range query.Children {
					if item.attr("subscription") != "remove" {
						return c.iqError(n, "not-allowed")
					}
					target, e := c.s.Service.ResolveTarget(ctx, c.id.AccountID, item.attr("jid"))
					if e != nil {
						return c.iqError(n, "service-unavailable")
					}
					if e := c.s.Service.Core.RemoveFriend(ctx, c.id.AccountID, target); e != nil {
						if status.Code(e) == codes.PermissionDenied {
							return c.iqError(n, "forbidden")
						}
						return c.iqError(n, "service-unavailable")
					}
				}
				return c.iq(n, "")
			}
			if kind != "get" {
				return c.iqError(n, "bad-request")
			}
			return c.rosterReply(ctx, n)
		}
		if n.child(storedNS, "fetch") != nil {
			if e := c.iq(n, `<fetch xmlns="`+storedNS+`"/>`); e != nil {
				return e
			}
			return c.sendStored(ctx)
		}
		if q := n.child("jabber:iq:privacy", "query"); q != nil && kind == "get" {
			return c.iq(n, `<query xmlns="jabber:iq:privacy"/>`)
		}
		if n.child("urn:xmpp:ping", "ping") != nil {
			return c.iq(n, "")
		}
		return c.iqError(n, "service-unavailable")
	case "presence":
		if !c.bound {
			return fmt.Errorf("presence before bind")
		}
		return c.onPresence(ctx, n)
	case "message":
		return c.handleMessage(ctx, n)
	}
	return nil
}
func (c *client) expire() {
	c.stateMu.Lock()
	id := c.session
	c.session = ""
	c.available = false
	c.stateMu.Unlock()
	if id != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.s.Service.Core.ExpirePresence(ctx, id)
		if c.s.Service.Inbox != nil {
			c.s.Service.Inbox.PutPresence(ctx, c.id.AccountID, "")
		}
	}
}
func (c *client) maintain(ctx context.Context) {
	tick := time.NewTicker(min(c.s.PollInterval, c.s.KeepAliveInterval, time.Second))
	defer tick.Stop()
	lastPoll := time.Time{}
	nextBeat := time.Time{}
	nextKeepAlive := time.Now().Add(c.s.KeepAliveInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if !now.Before(nextKeepAlive) {
				if e := c.send("\n"); e != nil {
					c.s.Log.Info("NP stream keepalive failed", "online_id", c.id.OnlineID, "error", e)
					c.conn.Close()
					return
				}
				nextKeepAlive = now.Add(c.s.KeepAliveInterval)
			}
			if now.UnixMilli() >= c.id.Expires {
				c.conn.Close()
				return
			}
			c.stateMu.Lock()
			session := c.session
			lease := c.lease
			c.stateMu.Unlock()
			if session != "" && now.After(nextBeat) {
				n, e := c.s.Service.Core.HeartbeatPresence(ctx, session)
				if e != nil {
					c.conn.Close()
					return
				}
				if n > 0 {
					lease = n
				}
				nextBeat = now.Add(time.Duration(max(1, lease/3)) * time.Second)
			}
			if now.Sub(lastPoll) >= c.s.PollInterval {
				// Recheck bans/link revocation even for quiet sessions.
				if e := c.s.Service.Recheck(ctx, c.id); e != nil {
					if ctx.Err() != nil {
						return
					}
					c.s.Log.Warn("NP stream identity check failed", "online_id", c.id.OnlineID, "error", e)
					c.conn.Close()
					return
				}
				if e := c.refresh(ctx); e != nil {
					if ctx.Err() != nil {
						return
					}
					c.s.Log.Warn("NP stream refresh failed", "online_id", c.id.OnlineID, "error", e)
					c.conn.Close()
					return
				}
				lastPoll = now
			}
		}
	}
}
func (c *client) onPresence(ctx context.Context, n node) error {
	switch n.attr("type") {
	case "unavailable":
		c.expire()
		return nil
	case "subscribe", "subscribed", "unsubscribe", "unsubscribed":
		target, e := c.s.Service.ResolveTarget(ctx, c.id.AccountID, n.attr("to"))
		if e != nil {
			return e
		}
		switch n.attr("type") {
		case "subscribe":
			e = c.s.Service.Core.RequestFriend(ctx, c.id.AccountID, target)
		case "subscribed":
			e = c.s.Service.Core.AcceptFriend(ctx, c.id.AccountID, target)
		default:
			e = c.s.Service.Core.RemoveFriend(ctx, c.id.AccountID, target)
		}
		if e != nil {
			if status.Code(e) == codes.PermissionDenied {
				return c.refresh(ctx)
			}
			return e
		}
		return c.refresh(ctx)
	case "":
	default:
		return nil
	}
	c.stateMu.Lock()
	session := c.session
	c.stateMu.Unlock()
	if session == "" {
		session, lease, e := c.s.Service.Core.RegisterPresence(ctx, c.id.AccountID, "", c.jid, c.s.Service.Client, c.s.Service.OS)
		if e != nil {
			return e
		}
		c.stateMu.Lock()
		c.session = session
		c.lease = lease
		c.stateMu.Unlock()
	}
	c.stateMu.Lock()
	c.available = true
	c.presence = n.Children
	c.stateMu.Unlock()
	data := presenceData(n.Children)
	if svc := c.s.Service; svc.Inbox != nil {
		// The game's presence data (Minecraft hosting: the room id and session blob) rides in the console's presence children. The core's
		// presence has no field for it, so the PS3 side keeps it (like message attachments) and shows it again to the friends who see this
		// account online. Without a stored copy the friend would see the status line only and could not join the world.
		if e := svc.Inbox.PutPresence(ctx, c.id.AccountID, data); e != nil {
			c.s.Log.Warn("NP presence data not stored", "account", c.id.AccountID, "error", e)
		}
	}
	c.s.Log.Info("NP presence set", "account", c.id.AccountID, "online_id", c.id.OnlineID, "children", presenceNames(n.Children), "data_bytes", len(data))
	// Every presence a console sets, in full, with each base64 data blob also as hex: a real console's hosting stanza is the template the
	// bridge builds from (bridge.go hostingChildren).
	var all strings.Builder
	for _, ch := range n.Children {
		all.WriteString(encoded(ch))
	}
	c.s.Log.Info("NP presence xml", "account", c.id.AccountID, "online_id", c.id.OnlineID, "xml", all.String(), "blobs_hex", blobsHex(n.Children))
	return c.refresh(ctx)
}
func (c *client) rosterReply(ctx context.Context, n node) error {
	friends, e := c.s.Service.Roster(ctx, c.id.AccountID)
	if e != nil {
		return c.iqError(n, "service-unavailable")
	}
	outgoing, e := c.s.Service.Pending(ctx, c.id.AccountID, false)
	if e != nil {
		return c.iqError(n, "service-unavailable")
	}
	var b strings.Builder
	b.WriteString(`<query xmlns="` + rosterNS + `">`)
	c.stateMu.Lock()
	c.roster = map[string]community.Friend{}
	for _, f := range friends {
		c.roster[f.AccountID] = f
		b.WriteString(rosterItem(f, false))
	}
	for _, f := range outgoing {
		b.WriteString(rosterItem(f, true))
	}
	c.stateMu.Unlock()
	b.WriteString(`</query>`)
	if e = c.iq(n, b.String()); e != nil {
		return e
	}
	c.s.Log.Info("NP roster sent", "account", c.id.AccountID, "online_id", c.id.OnlineID, "friends", len(friends), "pending_out", len(outgoing))
	return c.refresh(ctx)
}
func rosterItem(f community.Friend, pending bool) string {
	ask := ""
	if pending {
		ask = ` ask="subscribe" asked="subscribe"`
	}
	return `<item jid=` + attr(f.JID()) + ` name=` + attr(f.DisplayName) + ` subscription=` + attr(f.Subscription) + ask + `><group>OpenPak</group></item>`
}

// refresh polls the canonical graph and live leases, pushing roster/presence
// changes to this authenticated viewer. No graph or long-lived presence is kept here.
func (c *client) refresh(ctx context.Context) error {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if !c.bound {
		return nil
	}
	friends, e := c.s.Service.Roster(ctx, c.id.AccountID)
	if e != nil {
		return e
	}
	ids := make([]string, 0, len(friends))
	for _, f := range friends {
		ids = append(ids, f.AccountID)
	}
	presence, e := c.s.Service.Core.Presence(ctx, ids)
	if e != nil {
		return e
	}
	byID := map[string]string{}
	var onlineIDs []string
	for _, p := range presence {
		byID[p.AccountId] = presenceStatus(p.Namespace, p.Client, p.TitleId)
		onlineIDs = append(onlineIDs, p.AccountId)
	}
	var data map[string]string
	if c.s.Service.Inbox != nil && len(onlineIDs) > 0 {
		if data, e = c.s.Service.Inbox.Presences(ctx, onlineIDs); e != nil {
			return e
		}
	}
	data = c.s.bridgedXML(data, onlineIDs) // games hosted on other consoles, for accounts whose own console shows none
	next := map[string]community.Friend{}
	for _, f := range friends {
		next[f.AccountID] = f
		old, exists := c.roster[f.AccountID]
		// LastSeenUnix is not part of the roster item; comparing it re-sent the item on every poll.
		if !exists || rosterItem(old, false) != rosterItem(f, false) {
			if e = c.send(`<iq type="set" id=` + attr("roster-"+f.OnlineID) + `><query xmlns="` + rosterNS + `">` + rosterItem(f, false) + `</query></iq>`); e != nil {
				return e
			}
		}
		status, online := byID[f.AccountID]
		// An online friend's last-seen moves every poll and the firmware counts each <presence>
		// as a new online friend (top-bar counter climbed), so only offline friends carry it.
		lastSeen := f.LastSeenUnix
		if online {
			lastSeen = 0
		}
		snapshot, _ := json.Marshal([]any{online, status, f.JID(), lastSeen, data[f.AccountID]})
		value := string(snapshot)
		if c.snapshot[f.AccountID] != value {
			kind := ""
			body := `<x xmlns="http://playstation.net/np/rt/profile"><name>` + escaped(f.DisplayName) + `</name></x>`
			if !online {
				kind = ` type="unavailable"`
				body += offlineActivity(f.LastSeenUnix)
			} else {
				body += `<status>` + escaped(status) + `</status>` + data[f.AccountID]
			}
			if e = c.send(`<presence from=` + attr(f.JID()+"/ps3") + ` to=` + attr(c.jid) + kind + `>` + body + `</presence>`); e != nil {
				return e
			}
			c.s.Log.Info("NP presence sent", "viewer", c.id.OnlineID, "friend", f.OnlineID, "online", online, "status", status)
			c.snapshot[f.AccountID] = value
		}
	}
	for id, f := range c.roster {
		if _, ok := next[id]; !ok {
			if e = c.send(`<presence from=` + attr(f.JID()+"/ps3") + ` type="unavailable"/><iq type="set" id=` + attr("remove-"+f.OnlineID) + `><query xmlns="` + rosterNS + `"><item jid=` + attr(f.JID()) + ` subscription="remove"/></query></iq>`); e != nil {
				return e
			}
			delete(c.snapshot, id)
		}
	}
	c.roster = next
	incoming, e := c.s.Service.Pending(ctx, c.id.AccountID, true)
	if e != nil {
		return e
	}
	for _, f := range incoming {
		key := "incoming:" + f.AccountID
		if c.snapshot[key] != "sent" {
			if e = c.send(`<presence from=` + attr(f.JID()) + ` type="subscribe"/>`); e != nil {
				return e
			}
			c.snapshot[key] = "sent"
		}
	}
	return nil
}

func offlineActivity(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return `<x xmlns="jabber:x:delay" stamp=` + attr(time.Unix(unix, 0).UTC().Format(time.RFC3339)) + `/>`
}

var hexTitleID = regexp.MustCompile(`^[0-9A-Fa-f]{16}$`)

// Prefer a recognized client name; otherwise identify the console network.
func presenceStatus(namespace, client, title string) string {
	platform := map[string]string{
		"np": "PS3", "ps3": "PS3",
		"xbox360": "Xbox 360", "xbox-360": "Xbox 360", "xbl": "Xbox 360",
		"wii": "Wii", "wiiu": "Wii U", "switch": "Switch",
		"3ds": "3DS", "nds": "NDS", "ds": "NDS",
	}[strings.ToLower(strings.TrimSpace(namespace))]
	if platform == "" {
		platform = "OpenPak"
	}
	cSlug := strings.ToLower(strings.TrimSpace(client))
	emulator := map[string]string{
		"harbor": "Harbor", "lemonx": "LemoNX", "quay": "Quay", "marina": "Marina", "berth": "Berth",
		"pier": "Pier", "wharf": "Wharf", "cemu": "Cemu",
		"azahar": "Azahar", "dolphin": "Dolphin", "melonds": "melonDS",
		"recomp": "Recomp", "recomp-horizons": "Project Horizons", "recomp-nxnative": "nxnative",
		"recomp-droidplay": "DroidPlay", "recomp-mhgu": "MHGU Recomp", "recomp-opensmash": "OpenSmash",
		"recomp-mk8dx": "Racing 8 DX", "recomp-superstars": "Superstars Recomp",
		"recomp-smo": "SMO Recomp", "recomp-sp2": "Splatoon 2 Recomp",
		"recomp-wonder": "Super Mario Wonder Recomp", "recomp-swsh": "SwSh Recomp",
	}[cSlug]
	if emulator == "" && strings.HasPrefix(cSlug, "recomp-") && len(cSlug) > len("recomp-") {
		parts := strings.FieldsFunc(strings.TrimPrefix(cSlug, "recomp-"), func(r rune) bool { return r == '-' || r == '_' })
		for i, p := range parts {
			if p != "" {
				parts[i] = strings.ToUpper(p[:1]) + p[1:]
			}
		}
		if len(parts) > 0 {
			emulator = strings.Join(parts, " ")
		} else {
			emulator = "Recomp"
		}
	}
	if emulator != "" {
		platform = emulator
	}
	status := "Online on " + platform
	if title != "" {
		// ponytail: raw title ids (16 hex digits) are noise to a player, no name lookup exists yet
		if !hexTitleID.MatchString(title) {
			status += " — " + title
		}
	}
	return status
}

// presenceData is the XML of the presence children a friend should see again: everything the console sent except its own profile (the
// relay writes the profile itself, from the account) and its status (the relay writes one from the core's presence). Capped so a console cannot
// park an arbitrary document in the store.
func presenceData(children []node) string {
	var b strings.Builder
	for _, ch := range children {
		if ch.Name.Space == profileNS || (ch.Name.Local == "status" && (ch.Name.Space == "" || ch.Name.Space == clientNS)) {
			continue
		}
		b.WriteString(encoded(ch))
	}
	if b.Len() > maxPresenceData {
		return ""
	}
	return b.String()
}

const (
	profileNS       = "http://playstation.net/np/rt/profile"
	maxPresenceData = 4096
)

// presenceNames lists the child element names of a presence, for the log (never their content).
func presenceNames(children []node) []string {
	var out []string
	for _, ch := range children {
		out = append(out, ch.Name.Space+" "+ch.Name.Local)
	}
	return out
}

// blobsHex lists the hex of every base64 inline data element of a presence (the game's blob), for the log.
func blobsHex(children []node) []string {
	var out []string
	var walk func(n node)
	walk = func(n node) {
		if n.Name.Local == "data" && n.attr("inline") == "base64" {
			if raw, e := base64.StdEncoding.DecodeString(strings.TrimSpace(n.Text)); e == nil {
				out = append(out, hex.EncodeToString(raw))
			}
		}
		for _, ch := range n.Children {
			walk(ch)
		}
	}
	for _, ch := range children {
		walk(ch)
	}
	return out
}
