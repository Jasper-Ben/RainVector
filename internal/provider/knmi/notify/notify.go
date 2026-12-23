// SPDX-License-Identifier: MIT

// Package notify turns the KNMI Notification Service into the event stream
// the ingestion loop reads (DESIGN.md 4.2 step 1).
//
// The service is MQTT over TLS: the broker is mqtt.dataplatform.knmi.nl on
// port 443, the key is the CONNECT packet's password field, and a file event
// arrives as a CloudEvents JSON document on a topic naming its dataset,
// version, and whether the file was created or updated
// (https://developer.dataplatform.knmi.nl/notification-service). QoS 1 is
// used for both halves of a subscription: at-least-once delivery, plus a
// persistent session, is what replays the events that arrived while the
// connection was down — for up to the broker's 24-hour retention.
//
// Events remain hints. The stream carries a file's dataset, version, and
// name; the ingestion loop decides what any of it means against the Open
// Data listing, where records and corrections actually live.
package notify

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
)

// BrokerURL names KNMI's notification broker: MQTT over WebSockets on the
// TLS port, the path paho's WebSockets transport uses by convention.
const BrokerURL = "wss://mqtt.dataplatform.knmi.nl:443/mqtt"

// TopicPrefix is where file events of the KNMI Data Platform live, before
// the dataset name, version, and created/updated suffix.
const TopicPrefix = "dataplatform/file/v1"

// Subscriber is an ingest.Subscriber for one dataset version. Its zero value
// is not usable; BrokerURL (unless set), at minimum, is required — and in
// production it stays at its default because there is one public broker.
type Subscriber struct {
	// BrokerURL defaults to BrokerURL. A test points it at tcp://127.0.0.1
	// and its own broker; nothing else may point elsewhere with the key
	// still set — the key is the broker's password, so the URL's host
	// deserves the same care a credentials-bearing API endpoint does
	// (opendata's EndpointAllowed says why).
	BrokerURL string

	// ClientID identifies this subscription's session at the broker. A
	// deployment should give it a stable value: the broker keys the session
	// — and the messages it stores for replay — to the client id, so a
	// changing id throws away the replay buffer that makes reconnects
	// cheap. Empty means one random id per subscription, which still works,
	// just with reconciliation instead of replay doing the catching up.
	ClientID string

	// Password is the Notification Service key. It is never logged and
	// never travels anywhere but a CONNECT packet.
	Password string

	// Dataset and Version name what to watch; empty defaults to the only
	// product a cache ingests, KNMI's nowcast.
	Dataset, Version string

	// TLSConfig, when nil, means the system certificate pool, which is the
	// answer except for a test broker on loopback.
	TLSConfig *tls.Config

	// KeepAlive spaces the PINGREQs; KNMI's own examples use 60 seconds.
	KeepAlive time.Duration
}

// Subscribe opens a fresh MQTT session and hands back its event stream. The
// channel closes when the connection is lost — the stream never survives its
// transport, because a stream that silently stopped delivering would keep a
// cache faithfully reconciling nothing; the ingestion loop treats the close
// as the reconnect cue and reconciles against the listing before asking for
// a new session.
func (s *Subscriber) Subscribe(ctx context.Context) (<-chan ingest.Event, error) {
	dataset, version := s.Dataset, s.Version
	if dataset == "" {
		dataset = "radar_forecast"
	}
	if version == "" {
		version = "2.0"
	}
	url := s.BrokerURL
	if url == "" {
		url = BrokerURL
	}
	if err := endpointAllowed(url); err != nil {
		return nil, err
	}
	keepAlive := s.KeepAlive
	if keepAlive == 0 {
		keepAlive = time.Minute
	}
	out := make(chan ingest.Event, 64)
	filter := fmt.Sprintf("%s/%s/%s/#", TopicPrefix, dataset, version)

	options := mqtt.NewClientOptions().
		AddBroker(url).
		SetClientID(s.ClientID).
		SetUsername("token"). // the username is documented as unused; the key is the password
		SetPassword(s.Password).
		SetCleanSession(false).
		SetAutoReconnect(false).
		SetConnectTimeout(15 * time.Second).
		SetKeepAlive(keepAlive).
		SetPingTimeout(10 * time.Second)
	if s.TLSConfig != nil {
		options.SetTLSConfig(s.TLSConfig)
	}

	// Closing the stream and delivering into it share one lock: paho's
	// callbacks run on its own goroutines, and a send that races a close
	// is a panic, not a miss. The flag makes "closed" mean the same thing
	// to both sides.
	var (
		deliverMu sync.Mutex
		closed    bool
		dead      = make(chan struct{})
		closeAll  = func() {
			deliverMu.Lock()
			defer deliverMu.Unlock()
			if !closed {
				closed = true
				close(out)
				close(dead)
			}
		}
	)
	options.OnConnectionLost = func(_ mqtt.Client, _ error) { closeAll() }

	// The handler is registered before the connection is even opened.
	// The session is persistent, and a broker that still holds it replays
	// the day's missed events the moment CONNACK is answered — before any
	// SUBSCRIBE could be sent. A route that arrived late would drop those
	// replays unacknowledged until the next poll (#11).
	handler := func(_ mqtt.Client, message mqtt.Message) {
		event, ok := parseFileEvent(message.Payload())
		if !ok || event.Dataset != dataset || event.Version != version {
			return
		}
		deliverMu.Lock()
		defer deliverMu.Unlock()
		if closed {
			return
		}
		select {
		case out <- event:
		default:
			// The stream is full, which means the loop is busy
			// reconciling whatever did arrive. One more hint about
			// provider churn is the cheapest thing to lose; a
			// handler that blocks would stall QoS 1 acknowledgements
			// for every later event (the broker's own docs warn
			// exactly about this).
		}
	}

	client := mqtt.NewClient(options)
	client.AddRoute(filter, handler)
	token := client.Connect()
	if !token.WaitTimeout(15 * time.Second) {
		client.Disconnect(0)
		return nil, fmt.Errorf("the KNMI notification broker at %s did not answer in time", hostOf(url))
	}
	if err := token.Error(); err != nil {
		client.Disconnect(0)
		return nil, fmt.Errorf("the KNMI notification broker refused this session: %v", errWithoutSecret(err))
	}

	// The subscription is asked for here, in the open, rather than from an
	// on-connect callback: with reconnection switched off the callback
	// fires exactly once, and a subscription asked for in the open can be
	// refused loudly. A SUBACK carrying failure (0x80) is a refusal paho
	// files under Result, not Error — a client that missed it would sit
	// connected and subscribed to nothing, the one failure mode this
	// package must not have (#11).
	subscription := client.Subscribe(filter, 1, handler)
	// The SUBACK's answer lives on the concrete token: paho hands the
	// caller an interface, the granted codes sit behind it — and they are
	// only there once the exchange has finished. A token that never
	// answered is gone before its half-written result is ever read.
	if !subscription.WaitTimeout(15 * time.Second) {
		client.Disconnect(0)
		closeAll()
		return nil, fmt.Errorf("the KNMI notification broker did not answer the subscription for %s in time", filter)
	}
	grantedRefusal := false
	if token, ok := subscription.(*mqtt.SubscribeToken); ok {
		grantedRefusal = refused(token.Result())
	}
	if subscription.Error() != nil || grantedRefusal {
		client.Disconnect(0)
		closeAll()
		if err := subscription.Error(); err != nil {
			return nil, fmt.Errorf("the KNMI notification broker refused the subscription: %v", errWithoutSecret(err))
		}
		return nil, fmt.Errorf("the KNMI notification broker granted no subscription for %s", filter)
	}

	// Whichever way the stream dies — context, lost connection, refused
	// subscription — the client goes with it. Holding a disconnected
	// client alive until the daemon shuts down would make every broker
	// hiccup cost a goroutine and its session forever.
	go func() {
		select {
		case <-ctx.Done():
			closeAll()
		case <-dead:
		}
		client.Disconnect(100) // milliseconds to wait for in-flight packets
	}()
	return out, nil
}

// refused reads a SUBACK's answer: paho hands back the granted QoS, and
// every code at or above 0x80 names a refusal rather than a level.
func refused(result any) bool {
	switch codes := result.(type) {
	case byte:
		return codes >= 0x80
	case []byte:
		for _, code := range codes {
			if code >= 0x80 {
				return true
			}
		}
	case map[string]byte: // what paho v1's SubscribeToken.Result returns
		for _, code := range codes {
			if code >= 0x80 {
				return true
			}
		}
	}
	return false
}

// fileEvent is the CloudEvents envelope KNMI publishes, narrowed to the
// fields a cache can use. The document also carries a signed Open Data URL,
// which this package deliberately does not even name: provenance comes from
// the listing, and a signed URL that reached a log would be a credential
// with an expiry date (docs/feasibility/knmi-domain-mask.md).
type fileEvent struct {
	Type string `json:"type"`
	Data struct {
		DatasetName    string `json:"datasetName"`
		DatasetVersion string `json:"datasetVersion"`
		Filename       string `json:"filename"`
	} `json:"data"`
}

func parseFileEvent(payload []byte) (ingest.Event, bool) {
	var one fileEvent
	if err := json.Unmarshal(payload, &one); err != nil || one.Data.Filename == "" {
		return ingest.Event{}, false
	}
	return ingest.Event{
		Dataset: one.Data.DatasetName,
		Version: one.Data.DatasetVersion,
		Name:    one.Data.Filename,
	}, true
}

// endpointAllowed keeps a key addressed to KNMI from being offered to just
// any host: the public broker, or loopback for the test broker, and nothing
// in between (the same rule opendata.EndpointAllowed enforces for the API).
func endpointAllowed(raw string) error {
	switch {
	case raw == BrokerURL:
		return nil
	case len(raw) > 7 && (raw[:6] == "tcp://" || raw[:6] == "ws://"):
		host := raw[6:]
		if slash := strings.IndexByte(host, '/'); slash >= 0 {
			host = host[:slash]
		}
		if colon := strings.IndexByte(host, ':'); colon >= 0 {
			host = host[:colon]
		}
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			return fmt.Errorf("a credentials-bearing notification endpoint must be KNMI's, not %s", host)
		}
		return nil
	case len(raw) > 8 && (raw[:5] == "tls://" || raw[:5] == "wss://"):
		if hostOf(raw) != "mqtt.dataplatform.knmi.nl" {
			return fmt.Errorf("a credentials-bearing notification endpoint must be KNMI's, not %s", hostOf(raw))
		}
		return nil
	}
	return fmt.Errorf("unsupported notification broker address")
}

func hostOf(raw string) string {
	rest := raw
	if at := strings.IndexByte(rest, ':'); at >= 0 {
		rest = rest[at+1:]
		for len(rest) > 0 && rest[0] == '/' {
			rest = rest[1:]
		}
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if colon := strings.IndexByte(rest, ':'); colon >= 0 {
		rest = rest[:colon]
	}
	return rest
}

// errWithoutSecret keeps paho's refusal text without letting the client id —
// which an operator may have made key-adjacent — or anything else echo the
// password back into a log.
func errWithoutSecret(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if at := strings.IndexByte(text, ':'); at >= 0 && at < 64 {
		text = text[:at]
	}
	return errors.New(text)
}
