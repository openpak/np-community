package xmpp

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"openpak/np-common/coreclient"
	"openpak/np-community/community"
)

type followPollFunc func(context.Context, uint64, int) ([]coreclient.Event, error)

func (f followPollFunc) PollEvents(ctx context.Context, since uint64, limit int) ([]coreclient.Event, error) {
	return f(ctx, since, limit)
}

type followChat struct {
	community.Chat
	get func(context.Context, int64) (community.ChatMessage, error)
}

func (c *followChat) Get(ctx context.Context, id int64) (community.ChatMessage, error) {
	return c.get(ctx, id)
}

func followPage(id int64, account string) []coreclient.Event {
	events := make([]coreclient.Event, followBatch)
	for i := range events {
		events[i] = coreclient.Event{Version: uint64(i + 1), Type: "other"}
	}
	events[followBatch/2] = coreclient.Event{
		Version: uint64(followBatch/2 + 1), Type: "message",
		AccountID: account, SubjectID: strconv.FormatInt(id, 10),
	}
	return events
}

func TestFollowChatFullBatchPacing(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				inbox := &community.MemoryInbox{}
				inbox.SetVersion(ctx, 0)
				var logs bytes.Buffer
				gets := 0
				chat := &followChat{get: func(context.Context, int64) (community.ChatMessage, error) {
					gets++
					if fail && gets == 1 {
						return community.ChatMessage{}, community.ErrChatUnavailable
					}
					return community.ChatMessage{ID: 7, To: "recipient"}, nil
				}}
				s := &Server{Service: &community.Service{Chat: chat, Inbox: inbox}, Log: slog.New(slog.NewTextHandler(&logs, nil))}
				page := followPage(7, "recipient")
				polls := 0
				var retrySince uint64
				var retryAfter time.Duration
				start := time.Now()
				poll := followPollFunc(func(_ context.Context, since uint64, _ int) ([]coreclient.Event, error) {
					polls++
					if polls == 1 {
						return page, nil
					}
					if polls == 2 {
						retrySince, retryAfter = since, time.Since(start)
						if fail {
							return page[int(since):], nil
						}
					}
					cancel()
					return nil, nil
				})
				s.FollowChat(ctx, poll, time.Second)
				wantSince, wantDelay, wantGets := uint64(followBatch), time.Duration(0), 1
				if fail {
					wantSince, wantDelay, wantGets = followBatch/2, time.Second, 2
				}
				if retrySince != wantSince || retryAfter != wantDelay || gets != wantGets {
					t.Fatalf("next poll: since=%d delay=%s gets=%d; want %d %s %d", retrySince, retryAfter, gets, wantSince, wantDelay, wantGets)
				}
				if v, ok, err := inbox.Version(ctx); err != nil || !ok || v != followBatch {
					t.Fatalf("saved version = %d, %v, %v", v, ok, err)
				}
			})
		})
	}
}

func TestFollowChatPollRecovery(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(strconv.FormatBool(stored), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				inbox := &community.MemoryInbox{}
				if stored {
					inbox.SetVersion(ctx, 0)
				}
				var logs bytes.Buffer
				s := &Server{Service: &community.Service{Chat: &followChat{}, Inbox: inbox}, Log: slog.New(slog.NewTextHandler(&logs, nil))}
				polls := 0
				poll := followPollFunc(func(context.Context, uint64, int) ([]coreclient.Event, error) {
					polls++
					if polls <= 2 {
						return nil, coreclient.ErrUnavailable
					}
					if polls == 4 {
						cancel()
					}
					return nil, nil
				})
				s.FollowChat(ctx, poll, time.Second)
				if got := strings.Count(logs.String(), "chat follower: poll recovered"); got != 1 {
					t.Fatalf("recovery records = %d, want 1; logs: %s", got, &logs)
				}
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "poll recovered") && (strings.Contains(line, "account=") || strings.Contains(line, "message=") || strings.Contains(line, "subject=")) {
						t.Fatalf("recovery log contains an identifier: %s", line)
					}
				}
			})
		})
	}
}

func TestFollowChatCancelRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		inbox := &community.MemoryInbox{}
		inbox.SetVersion(ctx, 0)
		attempted := make(chan struct{})
		chat := &followChat{get: func(context.Context, int64) (community.ChatMessage, error) {
			close(attempted)
			return community.ChatMessage{}, community.ErrChatUnavailable
		}}
		var logs bytes.Buffer
		s := &Server{Service: &community.Service{Chat: chat, Inbox: inbox}, Log: slog.New(slog.NewTextHandler(&logs, nil))}
		polls := 0
		poll := followPollFunc(func(context.Context, uint64, int) ([]coreclient.Event, error) {
			polls++
			if polls == 1 {
				return followPage(7, "recipient"), nil
			}
			return nil, nil
		})
		done := false
		go func() {
			s.FollowChat(ctx, poll, time.Hour)
			done = true
		}()
		<-attempted
		synctest.Wait()
		if polls != 1 {
			t.Errorf("polled %d times before the retry delay elapsed, want 1", polls)
		}
		cancel()
		synctest.Wait()
		if !done {
			t.Fatal("follower did not stop when the retry delay was canceled")
		}
		if v, _, _ := inbox.Version(ctx); v != followBatch/2 {
			t.Fatalf("cursor advanced past the failed event: %d", v)
		}
	})
}

func TestFollowChatReplaysFailedEventOnce(t *testing.T) {
	r := newRig(t, friends, false)
	base := r.svc.Chat
	gets := 0
	r.svc.Chat = &followChat{Chat: base, get: func(ctx context.Context, id int64) (community.ChatMessage, error) {
		gets++
		if gets == 1 {
			return community.ChatMessage{}, community.ErrChatUnavailable
		}
		return base.Get(ctx, id)
	}}
	r.inbox.SetVersion(r.ctx, 0)
	alice := r.login("a")
	id := r.chat.AddQuiet("c", "a", "text", "retry this message", time.Now())
	page := followPage(id, "a")
	ctx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()
	polls := 0
	poll := followPollFunc(func(_ context.Context, since uint64, _ int) ([]coreclient.Event, error) {
		polls++
		if polls <= 2 {
			return page[int(since):], nil
		}
		cancel()
		return nil, nil
	})
	done := make(chan struct{})
	go func() {
		r.srv.FollowChat(ctx, poll, time.Millisecond)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	if got := alice.next("message").child(clientNS, "body").Text; got != "retry this message" {
		t.Fatalf("message body = %q", got)
	}
	<-done
	if gets != 2 {
		t.Fatalf("Get attempts = %d, want one failure and one successful replay", gets)
	}
	if cursor, ok, err := r.inbox.Cursor(r.ctx, "a"); err != nil || !ok || cursor != id {
		t.Fatalf("delivery cursor = %d, %v, %v", cursor, ok, err)
	}
	alice.quiet(20 * time.Millisecond)
}
