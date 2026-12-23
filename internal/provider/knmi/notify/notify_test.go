// SPDX-License-Identifier: MIT

package notify_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/notify"
)

// TestTheNotificationStreamDeliversFileEvents is the adapter's whole promise:
// KNMI's broker announces a file, and the ingestion loop is handed an event
// naming it — with the dataset and version taken from the event's own body,
// not from a guess. It runs against an in-test MQTT broker speaking just
// enough MQTT 3.1.1 to be honest about what the adapter promises on the wire.
func TestTheNotificationStreamDeliversFileEvents(t *testing.T) {
	broker := startBroker(t)
	sub := &notify.Subscriber{
		BrokerURL: "tcp://" + broker.addr(),
		ClientID:  "rainvector-cache-test",
		Password:  "notification-key",
		Dataset:   "radar_forecast",
		Version:   "2.0",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := sub.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if !broker.waitSubscribed(5 * time.Second) {
		t.Fatal("the adapter never subscribed to the broker")
	}
	want := "dataplatform/file/v1/radar_forecast/2.0/#"
	if got := broker.filter(); got != want {
		t.Fatalf("subscribed to %q, want %q", got, want)
	}

	broker.publish("dataplatform/file/v1/radar_forecast/2.0/created", fileEventJSON(
		"radar_forecast", "2.0", "RAD_NL25_RAC_FM_202612130600.h5"))
	select {
	case event, open := <-stream:
		if !open {
			t.Fatal("the stream died before the announced file")
		}
		if event.Dataset != "radar_forecast" || event.Version != "2.0" ||
			event.Name != "RAD_NL25_RAC_FM_202612130600.h5" {
			t.Errorf("delivered %+v, want the file the broker announced", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the announced file never reached the stream")
	}

	// An event for another dataset arrives on a topic the subscription's
	// wildcard can still match (KNMI's brokers have been known to be
	// generous); it must not wake the cache for weather it does not fetch.
	broker.publish("dataplatform/file/v1/other_dataset/1.0/created", fileEventJSON(
		"other_dataset", "1.0", "something.h5"))
	select {
	case event, open := <-stream:
		if !open {
			t.Fatal("the stream died while a related subscription was alive")
		}
		t.Fatalf("an unrelated event was delivered: %+v", event)
	case <-time.After(300 * time.Millisecond):
	}

	// The broker dropping the connection closes the stream, which is the
	// ingestion loop's cue to reconcile before resubscribing: the gap the
	// dead connection leaves is exactly the gap a reconnect reconciliation
	// must close.
	broker.dropClients()
	select {
	case _, open := <-stream:
		if open {
			for range stream {
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream outlived its connection")
	}
}

// TestThePasswordTravelsOnlyAsAPassword: the notification key rides in the
// CONNECT packet's password field — that is KNMI's documented authentication
// — and appears in no topic, client id, or other visible surface.
func TestThePasswordTravelsOnlyAsAPassword(t *testing.T) {
	broker := startBroker(t)
	sub := &notify.Subscriber{
		BrokerURL: "tcp://" + broker.addr(),
		ClientID:  "rainvector-cache-visibility",
		Password:  "s3cr3t-notification-key",
		Dataset:   "radar_forecast",
		Version:   "2.0",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := sub.Subscribe(ctx); err != nil {
		t.Fatal(err)
	}
	if !broker.waitSubscribed(5 * time.Second) {
		t.Fatal("no subscription arrived")
	}
	if raw := broker.connectPacket(); !strings.Contains(raw, "s3cr3t-notification-key") {
		t.Error("the CONNECT packet did not carry the key as its password")
	}
	if at := strings.Index(broker.subscriptionsBytes(), "s3cr3t-notification-key"); at >= 0 {
		t.Error("the key leaked into a subscription payload")
	}
}

func fileEventJSON(dataset, version, filename string) string {
	payload, err := json.Marshal(map[string]any{
		"specversion": "1.0.0",
		"type":        "nl.knmi.dataplatform.file.created.v1",
		"source":      "https://dataplatform.knmi.nl",
		"data": map[string]string{
			"datasetName":    dataset,
			"datasetVersion": version,
			"filename":       filename,
		},
	})
	if err != nil {
		panic(err)
	}
	return string(payload)
}

// --- a deliberately small MQTT 3.1.1 broker, test-side only ---

type stubBroker struct {
	t        *testing.T
	listener net.Listener

	mu          sync.Mutex
	clients     []net.Conn
	connectRaw  string
	subs        []byte
	filterSeen  string
	subscribed  chan struct{}
	subOnce     sync.Once
	nextPacket  uint16
	droppedOnce bool
	refuse      bool // answer every SUBSCRIBE with the broker's "no"
	// replay makes CONNACK claim a kept session and queues a notification
	// the instant the connection opens — the state a reconnect walks into.
	replay        bool
	replayTopic   string
	replayPayload string
}

func startBroker(t *testing.T) *stubBroker {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &stubBroker{t: t, listener: listener, subscribed: make(chan struct{})}
	t.Cleanup(b.close)
	go b.accept()
	return b
}

func (b *stubBroker) addr() string { return b.listener.Addr().String() }

func (b *stubBroker) close() { b.listener.Close() }

func (b *stubBroker) accept() {
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		b.clients = append(b.clients, conn)
		b.mu.Unlock()
		go b.serve(conn)
	}
}

func (b *stubBroker) serve(conn net.Conn) {
	for {
		packetType, body, err := readPacket(conn)
		if err != nil {
			return
		}
		switch packetType {
		case 1: // CONNECT
			b.mu.Lock()
			b.connectRaw = fmt.Sprintf("%q", body)
			replay := b.replay
			b.mu.Unlock()
			ack := []byte{0x20, 0x02, 0x00, 0x00}
			if replay {
				ack[2] = 0x01 // session present
			}
			if _, err := conn.Write(ack); err != nil {
				return
			}
			if replay {
				b.publishTo(conn, b.replayTopic, b.replayPayload)
			}
		case 8: // SUBSCRIBE
			var subscribed bool
			b.mu.Lock()
			b.subs = append(b.subs, body...)
			b.filterSeen = subcribeFilters(body)
			subscribed = b.filterSeen != "" && !b.refuse
			b.mu.Unlock()
			pid := body[0:2]
			code := byte(0x01) // granted QoS 1
			if b.refuse {
				code = 0x80 // the protocol's refusal, filed under Result, not Error
			}
			ack := append(append([]byte{}, pid...), code)
			if _, err := conn.Write(append([]byte{0x90, byte(len(ack))}, ack...)); err != nil {
				return
			}
			if subscribed {
				b.subOnce.Do(func() { close(b.subscribed) })
			}
		case 12: // PINGREQ
			if _, err := conn.Write([]byte{0xd0, 0x00}); err != nil {
				return
			}
		case 14: // DISCONNECT
			conn.Close()
			return
		}
	}
}

func (b *stubBroker) waitSubscribed(within time.Duration) bool {
	select {
	case <-b.subscribed:
		return true
	case <-time.After(within):
		return false
	}
}

func (b *stubBroker) filter() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.filterSeen
}

func (b *stubBroker) connectPacket() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connectRaw
}

func (b *stubBroker) subscriptionsBytes() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return fmt.Sprintf("%q", b.subs)
}

func (b *stubBroker) dropClients() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.clients {
		c.Close()
	}
	b.clients = nil
}

// publish sends a QoS 1 PUBLISH, the level KNMI asks subscribers to use so a
// reconnect replays what was missed.
func (b *stubBroker) publish(topic, payload string) {
	b.mu.Lock()
	clients := append([]net.Conn(nil), b.clients...)
	b.mu.Unlock()
	for _, c := range clients {
		b.publishTo(c, topic, payload)
	}
}

func (b *stubBroker) publishTo(c net.Conn, topic, payload string) {
	b.mu.Lock()
	b.nextPacket++
	pid := b.nextPacket
	b.mu.Unlock()
	body := appendString(nil, topic)
	body = append(body, byte(pid>>8), byte(pid))
	body = append(body, payload...)
	packet := []byte{0x32}
	packet = append(packet, encodeRemainingLength(len(body))...)
	packet = append(packet, body...)
	if _, err := c.Write(packet); err != nil {
		b.t.Errorf("broker publish: %v", err)
	}
}

func appendString(dst []byte, s string) []byte {
	dst = append(dst, byte(len(s)>>8), byte(len(s)))
	return append(dst, s...)
}

func encodeRemainingLength(n int) []byte {
	var out []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			return out
		}
	}
}

func readPacket(conn net.Conn) (byte, []byte, error) {
	head := make([]byte, 1)
	if _, err := io.ReadFull(conn, head); err != nil {
		return 0, nil, err
	}
	multiplier, length := 1, 0
	for {
		b := make([]byte, 1)
		if _, err := io.ReadFull(conn, b); err != nil {
			return 0, nil, err
		}
		length += int(b[0]&0x7f) * multiplier
		if b[0]&0x80 == 0 {
			break
		}
		multiplier *= 128
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(conn, body); err != nil {
		return 0, nil, err
	}
	return head[0] >> 4, body, nil
}

// subscribeFilters extracts the printable topic filters of a SUBSCRIBE body,
// so a test can see what the adapter asked for — and whether the key rode
// along with it.
func subcribeFilters(body []byte) string {
	if len(body) < 5 {
		return ""
	}
	var filters []string
	rest := body[2:]
	for len(rest) > 2 {
		n := int(binary.BigEndian.Uint16(rest[:2]))
		if n <= 0 || len(rest) < 2+n+1 {
			break
		}
		filters = append(filters, string(rest[2:2+n]))
		rest = rest[2+n+1:]
	}
	if len(filters) == 0 {
		return ""
	}
	return strings.Join(filters, ",")
}

// TestASubscriptionTheBrokerRefusesFailsLoudly pins the quietest possible
// failure of the notification path: a SUBACK whose return code is 0x80 is
// not an error to paho — it is a result. A client that read only Error()
// would report a healthy subscription, deliver nothing forever, and leave
// the cache waiting on a stream that was never granted (#11).
func TestASubscriptionTheBrokerRefusesFailsLoudly(t *testing.T) {
	broker := startBroker(t)
	broker.mu.Lock()
	broker.refuse = true
	broker.mu.Unlock()
	sub := &notify.Subscriber{
		BrokerURL: "tcp://" + broker.addr(),
		ClientID:  "rainvector-cache-refusal",
		Password:  "notification-key",
	}
	stream, err := sub.Subscribe(context.Background())
	if err == nil {
		t.Fatalf("a broker that refused the subscription answered as if it had granted it; stream %p left open", stream)
	}
	if !strings.Contains(err.Error(), "refused") && !strings.Contains(err.Error(), "granted no subscription") {
		t.Errorf("the refusal says %q, want it to name the refusal", err)
	}
}

// TestAReplayOnAKeptSessionArrivesOnTheStream: KNMI's sessions are persistent,
// and a broker that has been holding one delivers the missed events the moment
// the connection is answered — before any SUBSCRIBE could be on its way. An
// adapter that registered its handler only with the SUBSCRIBE would drop
// exactly those events, on exactly the outage the replay exists to heal (#11).
func TestAReplayOnAKeptSessionArrivesOnTheStream(t *testing.T) {
	broker := startBroker(t)
	broker.mu.Lock()
	broker.replay = true
	broker.replayTopic = "dataplatform/file/v1/radar_forecast/2.0/created"
	broker.replayPayload = fileEventJSON("radar_forecast", "2.0", "RAD_NL25_RAC_FM_202610151200.h5")
	broker.mu.Unlock()
	sub := &notify.Subscriber{
		BrokerURL: "tcp://" + broker.addr(),
		ClientID:  "rainvector-cache-replay",
		Password:  "notification-key",
	}
	stream, err := sub.Subscribe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case event, open := <-stream:
		if !open {
			t.Fatal("the stream died before the replayed file")
		}
		if event.Name != "RAD_NL25_RAC_FM_202610151200.h5" {
			t.Errorf("replayed %+v, want the file the session was holding", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the replay that arrived before the SUBSCRIBE never reached the stream")
	}
}
