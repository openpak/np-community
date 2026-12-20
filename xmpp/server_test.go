package xmpp

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"openpak/np-common/coreclient"
	"openpak/np-common/fakecore"
	"openpak/np-common/identity"
	"openpak/np-common/ticket"
	"openpak/np-community/community"
)

func TestCoreFriendsPresenceAndDisconnect(t *testing.T) {
	const key = "core-key-core-key-core-key-core-key"
	f := fakecore.New(key)
	f.AddAccount(fakecore.Account{ID: "a", Email: "a@example.org", Password: "pw", DisplayName: "Alice", Country: "US"})
	f.AddAccount(fakecore.Account{ID: "b", DisplayName: "Bob", Country: "GB"})
	f.AddFriend("a", "b")
	core, e := coreclient.Dial("passthrough:///core", key, f.Serve(t)...)
	if e != nil {
		t.Fatal(e)
	}
	defer core.Close()
	acct, e := core.GetAccount(context.Background(), "a")
	if e != nil {
		t.Fatal(e)
	}
	id, err := identity.EnsureNPLink(context.Background(), core, acct)
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ticket.New(priv, nil)
	raw, e := signer.Issue(ticket.Identity{AccountID: id.AccountID, LinkID: id.LinkID, OnlineID: id.OnlineID, Country: "us", Service: "IV0001-NPXS01001_00"}, time.Hour)
	if e != nil {
		t.Fatal(e)
	}
	inbox := &community.MemoryInbox{}
	svc := &community.Service{Core: core, Tickets: signer, Client: "pier", OS: "linux", Inbox: inbox}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { done <- (&Server{Service: svc, PollInterval: 25 * time.Millisecond}).Serve(ctx, ln) }()
	conn, e := net.Dial("tcp", ln.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	d := xml.NewDecoder(reader)
	send := func(s string) {
		t.Helper()
		conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if _, e := conn.Write([]byte(s)); e != nil {
			t.Fatal(e)
		}
	}
	receive := func(want string) node {
		t.Helper()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for i := 0; i < 100; i++ {
			n, e := nextNode(d)
			if e != nil {
				t.Fatal("receive", want, e)
			}
			if n.Name.Local == want {
				return n
			}
		}
		t.Fatal("missing stanza", want)
		return node{}
	}
	open := `<stream:stream xmlns="jabber:client" xmlns:stream="http://etherx.jabber.org/streams" to="us.us.np.playstation.net" version="1.0">`
	send(open)
	if _, e = streamStart(d); e != nil {
		t.Fatal(e)
	}
	receive("features")
	send(`<auth xmlns="` + saslNS + `" mechanism="I5R-TICKET-AUTH">` + base64.StdEncoding.EncodeToString(raw) + `</auth>`)
	receive("success")
	d = xml.NewDecoder(reader)
	send(open)
	if _, e = streamStart(d); e != nil {
		t.Fatal(e)
	}
	receive("features")
	send(`<iq type="set" id="bind"><bind xmlns="` + bindNS + `"><resource>ps3</resource></bind></iq>`)
	receive("iq")
	send(`<iq type="get" id="roster"><query xmlns="` + rosterNS + `"/></iq>`)
	var roster node
	for i := 0; i < 20; i++ {
		n := receive("iq")
		if n.attr("id") == "roster" {
			roster = n
			break
		}
	}
	query := roster.child(rosterNS, "query")
	if query == nil || len(query.Children) != 1 || !strings.HasPrefix(query.Children[0].attr("jid"), "Bob@") {
		t.Fatalf("missing OpenPak friend: %+v", roster)
	}
	if _, e = core.GetLinkByAccount(ctx, "b"); e != nil {
		t.Fatal("friend without PS3 login was not migrated", e)
	}
	// The console's presence carries the game's presence data (Minecraft PS3 01.84: a 56-byte room blob, base64 here); the stanza layout
	// of a real console is not captured yet, so the relay keeps every child except the console's own profile and status, verbatim.
	blob := base64.StdEncoding.EncodeToString([]byte("0123456789012345678901234567890123456789012345678901234\x01"))
	send(`<presence><status>On XMB</status><x xmlns="http://playstation.net/np/rt/profile"><name>ignored</name></x>` +
		`<x xmlns="http://playstation.net/np/rt/presence" mode="gameSpecified"><data size="56">` + blob + `</data></x></presence>`)
	deadline := time.Now().Add(3 * time.Second)
	for f.Called("Sessions.RegisterSession") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	online, e := core.Presence(ctx, []string{"a"})
	if e != nil || len(online) != 1 || online[0].Client != "pier" {
		t.Fatal("core presence not registered", online, e)
	}
	// the console's own presence data is stored for its friends, without the profile and status the relay writes itself
	stored, _ := inbox.Presences(ctx, []string{"a"})
	if x := stored["a"]; !strings.Contains(x, blob) || strings.Contains(x, "ignored") || strings.Contains(x, "On XMB") {
		t.Fatalf("stored presence data %q", x)
	}
	// Bob's console sets presence data too: Alice sees it under his presence, next to the name and the status line
	const bobData = `<x xmlns="http://playstation.net/np/rt/presence" mode="gameSpecified"><data size="56">BOBBLOB=</data></x>`
	inbox.PutPresence(ctx, "b", bobData)
	friendSession, _, e := core.RegisterPresence(ctx, "b", "switch-game", "other-adapter", "harbor", "linux")
	if e != nil {
		t.Fatal(e)
	}
	defer core.ExpirePresence(ctx, friendSession)
	for i := 0; i < 20; i++ {
		n := receive("presence")
		if strings.HasPrefix(n.attr("from"), "Bob@") && n.attr("type") == "" {
			if n.child(clientNS, "status") == nil {
				t.Fatal("missing status")
			}
			px := n.child("http://playstation.net/np/rt/presence", "x")
			if px == nil || px.attr("mode") != "gameSpecified" || len(px.Children) != 1 || px.Children[0].Text != "BOBBLOB=" || px.Children[0].attr("size") != "56" {
				t.Fatalf("friend presence lacks the game's presence data: %+v", n)
			}
			if n.child("http://playstation.net/np/rt/profile", "x") == nil {
				t.Fatal("friend presence lacks the profile")
			}
			break
		}
		if i == 19 {
			t.Fatal("no friend presence")
		}
	}
	f.SetBlocked("b", "a", true)
	removed := false
	for i := 0; i < 20; i++ {
		n := receive("iq")
		if q := n.child(rosterNS, "query"); q != nil {
			for _, item := range q.Children {
				if item.attr("subscription") == "remove" {
					removed = true
				}
			}
		}
		if removed {
			break
		}
	}
	if !removed {
		t.Fatal("blocked friend remained on roster")
	}
	conn.Close()
	deadline = time.Now().Add(3 * time.Second)
	for f.Called("Sessions.ExpireSession") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	online, e = core.Presence(ctx, []string{"a"})
	if e != nil || len(online) != 0 {
		t.Fatal("disconnect did not expire core presence", online, e)
	}
	if gone, _ := inbox.Presences(ctx, []string{"a"}); len(gone) != 0 {
		t.Fatal("disconnect left the presence data behind", gone)
	}
	cancel()
	select {
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server failed to shut down")
	}
}
func TestXMLBounds(t *testing.T) {
	for _, input := range []string{`<iq>` + strings.Repeat(`<x>`, 20) + strings.Repeat(`</x>`, 20) + `</iq>`, `<iq>` + strings.Repeat("a", 40000) + `</iq>`} {
		if _, e := nextNode(xml.NewDecoder(strings.NewReader(input))); e == nil {
			t.Fatal("unbounded stanza accepted")
		}
	}
}

func TestXMLTokenByteLimit(t *testing.T) {
	q := &quotaReader{r: strings.NewReader(`<iq id="` + strings.Repeat("a", 100000) + `"/>`)}
	q.reset()
	if _, e := nextNode(xml.NewDecoder(q)); e == nil {
		t.Fatal("oversized attribute accepted")
	}
}

func TestIdleStreamReceivesServerKeepalive(t *testing.T) {
	const key = "core-key-core-key-core-key-core-key"
	f := fakecore.New(key)
	f.AddAccount(fakecore.Account{ID: "idle", DisplayName: "Idle"})
	core, e := coreclient.Dial("passthrough:///core", key, f.Serve(t)...)
	if e != nil {
		t.Fatal(e)
	}
	defer core.Close()
	link, e := core.ClaimOnlineID(context.Background(), "idle", "Idle")
	if e != nil {
		t.Fatal(e)
	}
	server, peer := net.Pipe()
	defer server.Close()
	defer peer.Close()
	c := &client{s: &Server{Service: &community.Service{Core: core}, Log: slog.Default(), PollInterval: 10 * time.Millisecond, KeepAliveInterval: 20 * time.Millisecond}, conn: server, id: ticket.Identity{AccountID: "idle", LinkID: link.LinkID, OnlineID: "Idle", Expires: time.Now().Add(time.Hour).UnixMilli()}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); c.maintain(ctx) }()
	// No incoming stanzas and no available presence: server traffic must still
	// arrive repeatedly, so the firmware's receive-idle timer can stay alive.
	for i := 0; i < 3; i++ {
		peer.SetReadDeadline(time.Now().Add(time.Second))
		var b [1]byte
		if _, e := peer.Read(b[:]); e != nil || b[0] != '\n' {
			t.Fatalf("missing idle heartbeat %d: %q %v", i, b, e)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("keepalive did not stop")
	}
}

// Whitespace must keep the transport alive even when XML has no stanza to emit.
func TestIdleReaderCountsWhitespace(t *testing.T) {
	server, peer := net.Pipe()
	defer server.Close()
	defer peer.Close()
	r := &idleReader{Conn: server, timeout: 200 * time.Millisecond}
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 5; i++ {
			time.Sleep(60 * time.Millisecond)
			if _, err := peer.Write([]byte("\n")); err != nil {
				done <- err
				return
			}
		}
		_, err := peer.Write([]byte(`<iq id="after-idle"/>`))
		done <- err
	}()
	n, err := nextNode(xml.NewDecoder(r))
	if err != nil {
		t.Fatal(err)
	}
	if n.attr("id") != "after-idle" {
		t.Fatal("missing stanza after keepalives")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := r.Read(b[:]); err == nil {
		t.Fatal("silent peer did not time out")
	}
}

func TestOfflineActivityUsesUTC(t *testing.T) {
	stamp := time.Date(2026, 10, 15, 12, 1, 32, 0, time.UTC)
	n, err := nextNode(xml.NewDecoder(strings.NewReader(offlineActivity(stamp.Unix()))))
	if err != nil || n.Name.Space != "jabber:x:delay" || n.attr("stamp") != "2026-10-15T12:01:32Z" {
		t.Fatalf("offline activity: %+v %v", n, err)
	}
	if offlineActivity(0) != "" {
		t.Fatal("unknown activity must not become epoch")
	}
}

func TestPresenceDisplayName(t *testing.T) {
	for _, tc := range []struct{ namespace, client, want string }{
		{"switch", "harbor", "Harbor"}, {"switch", "lemonx", "LemoNX"}, {"np", "pier", "Pier"},
		{"xbox360", "wharf", "Wharf"}, {"wiiu", "cemu", "Cemu"},
		{"wii", "dolphin", "Dolphin"}, {"wii", "", "Wii"},
		{"wiiu", "", "Wii U"}, {"switch", "", "Switch"},
		{"nds", "", "NDS"}, {"3ds", "", "3DS"},
		{"np", "unknown", "PS3"}, {"unknown", "", "OpenPak"},
	} {
		if got := presenceStatus(tc.namespace, tc.client, ""); got != "Online on "+tc.want {
			t.Errorf("presenceStatus(%q, %q) = %q", tc.namespace, tc.client, got)
		}
	}
	if got := presenceStatus("switch", "Harbor", "GAME"); got != "Online on Harbor — GAME" {
		t.Fatal(got)
	}
}

func TestPresenceStatusDropsRawTitleID(t *testing.T) {
	if got := presenceStatus("switch", "", "01009b500007c000"); got != "Online on Switch" {
		t.Fatalf("raw title id leaked: %q", got)
	}
	if got := presenceStatus("switch", "harbor", "Terraria"); got != "Online on Harbor — Terraria" {
		t.Fatalf("named title lost: %q", got)
	}
}

// Two authenticated streams: an NP signaling iq (udpp2p) addressed to the other console is forwarded
// with the sender's JID in from=, and its result comes back the other way. Before this, peer signaling
// got service-unavailable and activation between consoles could never start.
func TestSignalingForwardedBetweenClients(t *testing.T) {
	const key = "core-key-core-key-core-key-core-key"
	f := fakecore.New(key)
	f.AddAccount(fakecore.Account{ID: "a", Email: "a@example.org", Password: "pw", DisplayName: "Alice", Country: "US"})
	f.AddAccount(fakecore.Account{ID: "b", DisplayName: "Bob", Country: "GB"})
	f.AddFriend("a", "b")
	core, e := coreclient.Dial("passthrough:///core", key, f.Serve(t)...)
	if e != nil {
		t.Fatal(e)
	}
	defer core.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ticket.New(priv, nil)
	svc := &community.Service{Core: core, Tickets: signer, Client: "pier", OS: "linux"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go (&Server{Service: svc, PollInterval: 25 * time.Millisecond}).Serve(ctx, ln)
	dial := func(acctID string) (net.Conn, *xml.Decoder, string) {
		acct, e := core.GetAccount(ctx, acctID)
		if e != nil {
			t.Fatal(e)
		}
		id, err := identity.EnsureNPLink(ctx, core, acct)
		if err != nil {
			t.Fatal(err)
		}
		raw, e := signer.Issue(ticket.Identity{AccountID: id.AccountID, LinkID: id.LinkID, OnlineID: id.OnlineID, Country: "us", Service: "IV0001-NPXS01001_00"}, time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		conn, e := net.Dial("tcp", ln.Addr().String())
		if e != nil {
			t.Fatal(e)
		}
		reader := bufio.NewReader(conn)
		d := xml.NewDecoder(reader)
		send := func(s string) {
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if _, e := conn.Write([]byte(s)); e != nil {
				t.Fatal(e)
			}
		}
		open := `<stream:stream xmlns="jabber:client" xmlns:stream="http://etherx.jabber.org/streams" to="us.us.np.playstation.net" version="1.0">`
		send(open)
		if _, e = streamStart(d); e != nil {
			t.Fatal(e)
		}
		if _, e = nextNode(d); e != nil { // features
			t.Fatal(e)
		}
		send(`<auth xmlns="` + saslNS + `" mechanism="I5R-TICKET-AUTH">` + base64.StdEncoding.EncodeToString(raw) + `</auth>`)
		if _, e = nextNode(d); e != nil { // success
			t.Fatal(e)
		}
		d = xml.NewDecoder(reader)
		send(open)
		if _, e = streamStart(d); e != nil {
			t.Fatal(e)
		}
		if _, e = nextNode(d); e != nil { // features
			t.Fatal(e)
		}
		send(`<iq type="set" id="bind"><bind xmlns="` + bindNS + `"><resource>ps3</resource></bind></iq>`)
		return conn, d, id.OnlineID
	}
	waitIQ := func(d *xml.Decoder, id string) node {
		t.Helper()
		for i := 0; i < 100; i++ {
			n, e := nextNode(d)
			if e != nil {
				t.Fatal(e)
			}
			if n.Name.Local == "iq" && n.attr("id") == id {
				return n
			}
		}
		t.Fatalf("no iq %s", id)
		return node{}
	}
	aliceConn, aliceDec, aliceID := dial("a")
	defer aliceConn.Close()
	bobConn, bobDec, bobID := dial("b")
	defer bobConn.Close()
	waitIQ(aliceDec, "bind")
	waitIQ(bobDec, "bind")
	sendBob := `<iq type="set" id="sig1" to="` + aliceID + `@us.us.np.playstation.net/ps3"><query xmlns="` + udpp2pNS + `" action="offer" sid="3" psid="0" skey="000102030405060708090a0b0c0d0e0f" nattype="2"><candidate type="stun" address="203.0.113.5" port="3658"/></query></iq>`
	bobConn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, e := bobConn.Write([]byte(sendBob)); e != nil {
		t.Fatal(e)
	}
	got := waitIQ(aliceDec, "sig1")
	if !strings.HasPrefix(got.attr("from"), bobID+"@") || got.child(udpp2pNS, "query") == nil {
		t.Fatalf("forwarded stanza: %+v", got)
	}
	sendAlice := `<iq type="result" id="sig1" to="` + bobID + `@us.us.np.playstation.net/ps3"><query xmlns="` + udpp2pNS + `"/></iq>`
	aliceConn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, e := aliceConn.Write([]byte(sendAlice)); e != nil {
		t.Fatal(e)
	}
	back := waitIQ(bobDec, "sig1")
	if back.attr("type") != "result" || !strings.HasPrefix(back.attr("from"), aliceID+"@") {
		t.Fatalf("result stanza: %+v", back)
	}
	// Real firmware acks with a bare result (no query child) and bare errors; both must route too.
	for _, kind := range []string{"result", "error"} {
		ack := `<iq type="` + kind + `" id="bare-` + kind + `" to="` + bobID + `@us.us.np.playstation.net/ps3"/>`
		if _, e := aliceConn.Write([]byte(ack)); e != nil {
			t.Fatal(e)
		}
		got := waitIQ(bobDec, "bare-"+kind)
		if got.attr("type") != kind || !strings.HasPrefix(got.attr("from"), aliceID+"@") {
			t.Fatalf("bare %s: %+v", kind, got)
		}
	}
}

func TestDisconnectClosesOnlyThatAccountsStreams(t *testing.T) {
	s := &Server{clients: map[*client]struct{}{}}
	mk := func(acct string) net.Conn {
		a, b := net.Pipe()
		c := &client{s: s, conn: a}
		c.id.AccountID = acct
		s.clients[c] = struct{}{}
		return b
	}
	gone, kept := mk("a"), mk("b")
	defer kept.Close()
	if n := s.Disconnect("a"); n != 1 {
		t.Fatalf("closed %d", n)
	}
	gone.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := gone.Read(make([]byte, 1)); err == nil {
		t.Fatal("a's stream is still open")
	}
	if s.Disconnect("") != 0 {
		t.Fatal("an empty account matches nothing")
	}
}

// Simultaneous open between two consoles:
// Each console opens its RT stream on <cc>.<cc>.np.playstation.net (e.g. pt.pt / gb.gb),
// while its global own NpId and Matching2 member entry carry <cc>np<res> (pt.np / gb.np).
// Outgoing firmware stanzas omit from=, so the relay must stamp from= with the sender's
// NpId-option domain (<cc>.np.np.playstation.net/<res>), not its doubled-country stream
// domain; otherwise the peer's psid=0 handler creates a second, unreferenced connection.
// Headless relays that explicitly supply their own stream JID in from= keep it; spoofed
// or foreign from= values are always overwritten with the sender's NpId-option JID.
func TestSignalingSimultaneousOpenUsesNpIdOptionDomain(t *testing.T) {
	const key = "core-key-core-key-core-key-core-key"
	f := fakecore.New(key)
	f.AddAccount(fakecore.Account{ID: "ps3", DisplayName: "PS3Test", Country: "PT"})
	f.AddAccount(fakecore.Account{ID: "pier", DisplayName: "SwitchTest", Country: "GB"})
	f.AddFriend("ps3", "pier")
	core, e := coreclient.Dial("passthrough:///core", key, f.Serve(t)...)
	if e != nil {
		t.Fatal(e)
	}
	defer core.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ticket.New(priv, nil)
	svc := &community.Service{Core: core, Tickets: signer, Client: "ps3", OS: "ps3"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go (&Server{Service: svc, PollInterval: 25 * time.Millisecond}).Serve(ctx, ln)

	dial := func(acctID, country, streamDomain, resource string) (net.Conn, *xml.Decoder, string) {
		t.Helper()
		acct, e := core.GetAccount(ctx, acctID)
		if e != nil {
			t.Fatal(e)
		}
		id, err := identity.EnsureNPLink(ctx, core, acct)
		if err != nil {
			t.Fatal(err)
		}
		raw, e := signer.Issue(ticket.Identity{
			AccountID: id.AccountID, LinkID: id.LinkID, OnlineID: id.OnlineID,
			Country: country, Service: "IV0001-NPXS01001_00",
		}, time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		conn, e := net.Dial("tcp", ln.Addr().String())
		if e != nil {
			t.Fatal(e)
		}
		reader := bufio.NewReader(conn)
		d := xml.NewDecoder(reader)
		write := func(s string) {
			t.Helper()
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if _, e := conn.Write([]byte(s)); e != nil {
				t.Fatal(e)
			}
		}
		open := `<stream:stream xmlns="jabber:client" xmlns:stream="http://etherx.jabber.org/streams" to="` + streamDomain + `" version="1.0">`
		write(open)
		if _, e = streamStart(d); e != nil {
			t.Fatal(e)
		}
		if _, e = nextNode(d); e != nil {
			t.Fatal(e)
		}
		write(`<auth xmlns="` + saslNS + `" mechanism="I5R-TICKET-AUTH">` + base64.StdEncoding.EncodeToString(raw) + `</auth>`)
		if _, e = nextNode(d); e != nil {
			t.Fatal(e)
		}
		d = xml.NewDecoder(reader)
		write(open)
		if _, e = streamStart(d); e != nil {
			t.Fatal(e)
		}
		if _, e = nextNode(d); e != nil {
			t.Fatal(e)
		}
		write(`<iq type="set" id="bind"><bind xmlns="` + bindNS + `"><resource>` + resource + `</resource></bind></iq>`)
		return conn, d, id.OnlineID
	}
	waitIQ := func(conn net.Conn, d *xml.Decoder, id string) node {
		t.Helper()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for i := 0; i < 100; i++ {
			n, e := nextNode(d)
			if e != nil {
				t.Fatal(e)
			}
			if n.Name.Local == "iq" && n.attr("id") == id {
				return n
			}
		}
		t.Fatalf("no iq %s", id)
		return node{}
	}
	write := func(conn net.Conn, s string) {
		t.Helper()
		conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if _, e := conn.Write([]byte(s)); e != nil {
			t.Fatal(e)
		}
	}

	ps3Conn, ps3Dec, ps3ID := dial("ps3", "pt", "pt.pt.np.playstation.net", "ps3")
	defer ps3Conn.Close()
	pierConn, pierDec, pierID := dial("pier", "gb", "gb.gb.np.playstation.net", "ps3")
	defer pierConn.Close()

	// Bind reply keeps the stream domain as before.
	if b := waitIQ(ps3Conn, ps3Dec, "bind"); !strings.Contains(encoded(b), ps3ID+"@pt.pt.np.playstation.net/ps3") {
		t.Fatalf("bind jid changed: %s", encoded(b))
	}
	if b := waitIQ(pierConn, pierDec, "bind"); !strings.Contains(encoded(b), pierID+"@gb.gb.np.playstation.net/ps3") {
		t.Fatalf("bind jid changed: %s", encoded(b))
	}

	ps3OptJID := ps3ID + "@pt.np.np.playstation.net/ps3"
	pierOptJID := pierID + "@gb.np.np.playstation.net/ps3"

	// Simultaneous open: both consoles omit from= and send psid="0" offers toward the peer's NpId-option JID.
	write(ps3Conn, `<iq type="set" id="ps3-off" to="`+pierOptJID+`"><query xmlns="`+udpp2pNS+`" action="offer" sid="48959" psid="0" skey="000102030405060708090a0b0c0d0e0f" nattype="2"><candidate type="local" address="10.87.0.11" port="3658"/></query></iq>`)
	write(pierConn, `<iq type="set" id="pier-off" to="`+ps3OptJID+`"><query xmlns="`+udpp2pNS+`" action="offer" sid="14471" psid="0" skey="101112131415161718191a1b1c1d1e1f" nattype="2"><candidate type="local" address="10.87.0.2" port="3658"/></query></iq>`)

	gotByPier := waitIQ(pierConn, pierDec, "ps3-off")
	if gotByPier.attr("from") != ps3OptJID || gotByPier.attr("to") != pierOptJID {
		t.Fatalf("ps3->pier offer: from=%q to=%q, want from=%q to=%q", gotByPier.attr("from"), gotByPier.attr("to"), ps3OptJID, pierOptJID)
	}
	gotByPS3 := waitIQ(ps3Conn, ps3Dec, "pier-off")
	if gotByPS3.attr("from") != pierOptJID || gotByPS3.attr("to") != ps3OptJID {
		t.Fatalf("pier->ps3 offer: from=%q to=%q, want from=%q to=%q", gotByPS3.attr("from"), gotByPS3.attr("to"), pierOptJID, ps3OptJID)
	}

	// Bare firmware result acks without from= also carry the NpId-option domain.
	write(ps3Conn, `<iq type="result" id="pier-off" to="`+pierOptJID+`"/>`)
	write(pierConn, `<iq type="result" id="ps3-off" to="`+ps3OptJID+`"/>`)
	if ack := waitIQ(pierConn, pierDec, "pier-off"); ack.attr("type") != "result" || ack.attr("from") != ps3OptJID {
		t.Fatalf("ps3 bare ack: %+v", ack)
	}
	if ack := waitIQ(ps3Conn, ps3Dec, "ps3-off"); ack.attr("type") != "result" || ack.attr("from") != pierOptJID {
		t.Fatalf("pier bare ack: %+v", ack)
	}

	// Netinfo get/result without from= carries the NpId-option domain too.
	write(pierConn, `<iq type="get" id="ni1" to="`+ps3OptJID+`"><query xmlns="`+netinfoNS+`"/></iq>`)
	if ni := waitIQ(ps3Conn, ps3Dec, "ni1"); ni.attr("from") != pierOptJID {
		t.Fatalf("netinfo from=%q, want %q", ni.attr("from"), pierOptJID)
	}

	// Compatibility with headless Go relays (minecraft/terraria ps3join): an explicit self-owned stream JID in from=
	// is preserved so relays whose Matching2 login 0x0b carries <cc><cc>ps3 still match on the host console.
	pierStreamJID := pierID + "@gb.gb.np.playstation.net/ps3"
	write(pierConn, `<iq type="set" id="relay-off" to="`+ps3OptJID+`" from="`+pierStreamJID+`"><query xmlns="`+udpp2pNS+`" action="offer" sid="14472" psid="48959" skey="101112131415161718191a1b1c1d1e1f" nattype="1"/></iq>`)
	if relay := waitIQ(ps3Conn, ps3Dec, "relay-off"); relay.attr("from") != pierStreamJID {
		t.Fatalf("explicit self stream from=%q, want %q", relay.attr("from"), pierStreamJID)
	}

	// Spoofed or foreign from= values are never trusted and are replaced with the sender's NpId-option JID.
	for i, badFrom := range []string{ps3OptJID, pierID + "@evil.playstation.net/ps3", pierID + "@xx.yy.np.playstation.net/ps3", pierID + "@gb.gb.np.playstation.net/other"} {
		id := "spoof-" + string(rune('a'+i))
		write(pierConn, `<iq type="set" id="`+id+`" to="`+ps3OptJID+`" from="`+badFrom+`"><query xmlns="`+udpp2pNS+`" action="activated" sid="14471" psid="48959"/></iq>`)
		if got := waitIQ(ps3Conn, ps3Dec, id); got.attr("from") != pierOptJID {
			t.Fatalf("spoof %q became from=%q, want %q", badFrom, got.attr("from"), pierOptJID)
		}
	}
}
