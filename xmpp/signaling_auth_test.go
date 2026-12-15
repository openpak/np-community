package xmpp

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"openpak/np-common/coreclient"
	"openpak/np-common/fakecore"
	"openpak/np-common/identity"
	"openpak/np-common/ticket"
	"openpak/np-community/community"
)

type failingWriteConn struct {
	net.Conn
}

func (f failingWriteConn) Write([]byte) (int, error)          { return 0, errors.New("broken pipe") }
func (f failingWriteConn) SetWriteDeadline(time.Time) error   { return nil }

func TestSignalingAuthorizationStrangerRejectedAndPendingReplyAllowed(t *testing.T) {
	const key = "core-key-core-key-core-key-core-key"
	f := fakecore.New(key)
	f.AddAccount(fakecore.Account{ID: "a", DisplayName: "Alice", Country: "US"})
	f.AddAccount(fakecore.Account{ID: "b", DisplayName: "Bob", Country: "GB"})
	f.AddAccount(fakecore.Account{ID: "c", DisplayName: "Mallory", Country: "US"})
	f.AddFriend("a", "b") // Alice and Bob are friends; Mallory is a stranger.

	core, e := coreclient.Dial("passthrough:///core", key, f.Serve(t)...)
	if e != nil {
		t.Fatal(e)
	}
	defer core.Close()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ticket.New(priv, nil)
	svc := &community.Service{Core: core, Tickets: signer, Client: "ps3", OS: "ps3"}

	var sharedRoom atomic.Bool
	srv := &Server{
		Service:      svc,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		PollInterval: 25 * time.Millisecond,
		ShareRoom: func(_ context.Context, acctA, acctB string) bool {
			return sharedRoom.Load() && ((acctA == "a" && acctB == "c") || (acctA == "c" && acctB == "a"))
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	go srv.Serve(ctx, ln)

	dial := func(acctID string) (net.Conn, *xml.Decoder, string) {
		t.Helper()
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
		rd := bufio.NewReader(conn)
		d := xml.NewDecoder(rd)
		write := func(s string) {
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if _, e := conn.Write([]byte(s)); e != nil {
				t.Fatal(e)
			}
		}
		open := `<stream:stream xmlns="jabber:client" xmlns:stream="http://etherx.jabber.org/streams" to="us.us.np.playstation.net" version="1.0">`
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
		d = xml.NewDecoder(rd)
		write(open)
		if _, e = streamStart(d); e != nil {
			t.Fatal(e)
		}
		if _, e = nextNode(d); e != nil {
			t.Fatal(e)
		}
		write(`<iq type="set" id="bind"><bind xmlns="` + bindNS + `"><resource>ps3</resource></bind></iq>`)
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

	aliceConn, aliceDec, aliceID := dial("a")
	defer aliceConn.Close()
	bobConn, bobDec, bobID := dial("b")
	defer bobConn.Close()
	malConn, malDec, malID := dial("c")
	defer malConn.Close()

	waitIQ(aliceConn, aliceDec, "bind")
	waitIQ(bobConn, bobDec, "bind")
	waitIQ(malConn, malDec, "bind")

	aliceJID := aliceID + "@us.np.np.playstation.net/ps3"
	malJID := malID + "@us.np.np.playstation.net/ps3"

	// 1. Stranger Mallory sending udpp2p / netinfo / unsolicited result to Alice is rejected with <iq type="error"> forbidden.
	for _, stz := range []struct {
		id, xml string
	}{
		{"stranger-p2p", `<iq type="set" id="stranger-p2p" to="` + aliceJID + `"><query xmlns="` + udpp2pNS + `" action="offer"/></iq>`},
		{"stranger-net", `<iq type="get" id="stranger-net" to="` + aliceJID + `"><query xmlns="` + netinfoNS + `"/></iq>`},
		{"stranger-res", `<iq type="result" id="stranger-res" to="` + aliceJID + `"/>`},
	} {
		write(malConn, stz.xml)
		errIQ := waitIQ(malConn, malDec, stz.id)
		if errIQ.attr("type") != "error" || errIQ.child(clientNS, "error") == nil || errIQ.child(clientNS, "error").child(stanzaNS, "forbidden") == nil {
			t.Fatalf("%s: expected forbidden iq error, got %s", stz.id, encoded(errIQ))
		}
	}

	// 2. Authorized friend Bob sending udpp2p offer to Alice succeeds (and proves none of Mallory's stanzas reached Alice!).
	write(bobConn, `<iq type="set" id="friend-1" to="`+aliceJID+`"><query xmlns="`+udpp2pNS+`" action="offer"/></iq>`)
	got := waitIQ(aliceConn, aliceDec, "friend-1")
	if !strings.HasPrefix(got.attr("from"), bobID+"@") {
		t.Fatalf("friend offer wrong from: %s", encoded(got))
	}

	// 3. Pending reply authorization: Alice and Mallory temporarily share a room, Alice sends a signaling IQ ("room-iq-1"),
	// then they leave the room; Mallory's reply (type="result", id="room-iq-1") is STILL allowed once, and a replay is rejected!
	sharedRoom.Store(true)
	write(aliceConn, `<iq type="get" id="room-iq-1" to="`+malJID+`"><query xmlns="`+netinfoNS+`"/></iq>`)
	if got := waitIQ(malConn, malDec, "room-iq-1"); !strings.HasPrefix(got.attr("from"), aliceID+"@") {
		t.Fatalf("shared room signaling not forwarded: %s", encoded(got))
	}
	sharedRoom.Store(false)

	write(malConn, `<iq type="result" id="room-iq-1" to="`+aliceJID+`"/>`)
	if rep := waitIQ(aliceConn, aliceDec, "room-iq-1"); rep.attr("type") != "result" || !strings.HasPrefix(rep.attr("from"), malID+"@") {
		t.Fatalf("pending signaling reply not forwarded: %s", encoded(rep))
	}
	// Replay of the already-consumed ID is rejected with forbidden.
	write(malConn, `<iq type="result" id="room-iq-1" to="`+aliceJID+`"/>`)
	if errIQ := waitIQ(malConn, malDec, "room-iq-1"); errIQ.attr("type") != "error" || errIQ.child(clientNS, "error").child(stanzaNS, "forbidden") == nil {
		t.Fatalf("consumed pending id replay should be forbidden: %s", encoded(errIQ))
	}

	// 4. Blocked friend can no longer signal.
	f.SetBlocked("a", "b", true)
	write(bobConn, `<iq type="set" id="blocked-1" to="`+aliceJID+`"><query xmlns="`+udpp2pNS+`" action="offer"/></iq>`)
	if errIQ := waitIQ(bobConn, bobDec, "blocked-1"); errIQ.attr("type") != "error" || errIQ.child(clientNS, "error").child(stanzaNS, "forbidden") == nil {
		t.Fatalf("blocked friend should get forbidden: %s", encoded(errIQ))
	}
}

func TestSignalingPeerSendFailureReturnsRecipientUnavailable(t *testing.T) {
	srvConn, cliConn := net.Pipe()
	defer srvConn.Close()
	defer cliConn.Close()

	s := &Server{
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		clients: map[*client]struct{}{},
	}
	sender := &client{
		s:      s,
		conn:   srvConn,
		bound:  true,
		jid:    "Alice@us.us.np.playstation.net/ps3",
		id:     ticket.Identity{AccountID: "a", OnlineID: "Alice", Country: "us"},
		roster: map[string]community.Friend{"b": {AccountID: "b", OnlineID: "Bob"}},
	}
	peer := &client{
		s:      s,
		conn:   failingWriteConn{},
		bound:  true,
		jid:    "Bob@gb.gb.np.playstation.net/ps3",
		id:     ticket.Identity{AccountID: "b", OnlineID: "Bob", Country: "gb"},
		roster: map[string]community.Friend{"a": {AccountID: "a", OnlineID: "Alice"}},
	}
	s.clients[sender] = struct{}{}
	s.clients[peer] = struct{}{}

	stanza := node{
		Name: xml.Name{Space: clientNS, Local: "iq"},
		Attrs: []xml.Attr{
			{Name: xml.Name{Local: "type"}, Value: "set"},
			{Name: xml.Name{Local: "id"}, Value: "fail-1"},
			{Name: xml.Name{Local: "to"}, Value: "Bob@gb.np.np.playstation.net/ps3"},
		},
		Children: []node{{Name: xml.Name{Space: udpp2pNS, Local: "query"}}},
	}

	readDone := make(chan node, 1)
	go func() {
		cliConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := nextNode(xml.NewDecoder(cliConn))
		if err == nil {
			readDone <- n
		}
	}()

	if !sender.forwardSignaling(stanza) {
		t.Fatal("forwardSignaling should handle peer send failure")
	}
	select {
	case errIQ := <-readDone:
		if errIQ.Name.Local != "iq" || errIQ.attr("type") != "error" || errIQ.attr("id") != "fail-1" {
			t.Fatalf("unexpected error reply: %s", encoded(errIQ))
		}
		errEl := errIQ.child("", "error")
		if errEl == nil {
			errEl = errIQ.child(clientNS, "error")
		}
		if errEl == nil || errEl.child(stanzaNS, "recipient-unavailable") == nil {
			t.Fatalf("expected recipient-unavailable error, got %s", encoded(errIQ))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("sender did not receive recipient-unavailable error reply on peer.send failure")
	}
}
