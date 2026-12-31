package mqtt

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"sync"
	"time"

	"conduit/internal/config"

	pahomqtt "github.com/eclipse/paho.mqtt.golang"
)

// Connect timings (variables so tests can shorten them).
var (
	// initialConnectWait bounds how long Connect waits for the first
	// connection before returning and leaving paho retrying in the
	// background (H13).
	initialConnectWait = 2 * time.Second
	// connectRetryInterval is paho's wait between initial connect attempts.
	connectRetryInterval = 5 * time.Second
)

// Client wraps paho.mqtt.golang with auto-reconnect and topic subscription.
type Client struct {
	cfg        config.MQTTConfig
	pahoClient pahomqtt.Client
	onMessage  func(Event)

	mu        sync.RWMutex
	connected bool
	// subscribeRounds counts finished OnConnect subscription passes.
	subscribeRounds int
	// again lets one Reconnect in at a time.
	again sync.Mutex
}

// current is the connection in use, nil before the first Connect.
func (c *Client) current() pahomqtt.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.pahoClient
}

// setConnected notes a change of client's connection, unless Reconnect has
// put another in its place.
func (c *Client) setConnected(client pahomqtt.Client, up bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pahoClient == client {
		c.connected = up
	}
}

// Reconnect gives up the connection, or the attempts to make one, and
// starts over: the broker sends the retained messages again. It returns nil
// when the broker has not answered yet; the attempts go on.
func (c *Client) Reconnect(ctx context.Context) error {
	c.again.Lock()
	defer c.again.Unlock()
	c.mu.Lock()
	old := c.pahoClient
	c.pahoClient, c.connected = nil, false
	c.mu.Unlock()
	if old != nil {
		old.Disconnect(250)
	}
	return c.Connect(ctx)
}

// NewClient creates a new MQTT client (does not connect yet).
func NewClient(cfg config.MQTTConfig, onMessage func(Event)) *Client {
	// conduit-31jg.40: resolve a unique ID once so reconnects reuse it.
	cfg.ClientID = cfg.EffectiveClientID()
	return &Client{
		cfg:       cfg,
		onMessage: onMessage,
	}
}

// Connect establishes the MQTT connection and subscribes to configured topics.
func (c *Client) Connect(ctx context.Context) error {
	opts := pahomqtt.NewClientOptions()
	opts.AddBroker(c.cfg.BrokerURL)
	opts.SetClientID(c.cfg.ClientID)

	if c.cfg.Username != "" {
		opts.SetUsername(c.cfg.Username)
	}
	if c.cfg.Password != "" {
		opts.SetPassword(c.cfg.Password)
	}

	// TLS configuration
	if c.cfg.TLS != nil {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: c.cfg.TLS.Insecure,
		}
		opts.SetTLSConfig(tlsCfg)
	}

	// Auto-reconnect with backoff
	opts.SetAutoReconnect(true)
	opts.SetMaxReconnectInterval(2 * time.Minute)
	opts.SetConnectRetry(true)
	opts.SetConnectRetryInterval(connectRetryInterval)

	// Connection handlers
	opts.SetOnConnectHandler(func(client pahomqtt.Client) {
		log.Printf("[MQTT] Connected to %s", c.cfg.BrokerURL)
		c.setConnected(client, true)
		c.subscribeAll(client)
		c.mu.Lock()
		c.subscribeRounds++
		c.mu.Unlock()
	})

	opts.SetConnectionLostHandler(func(client pahomqtt.Client, err error) {
		log.Printf("[MQTT] Connection lost: %v", err)
		c.setConnected(client, false)
	})

	opts.SetReconnectingHandler(func(client pahomqtt.Client, opts *pahomqtt.ClientOptions) {
		debugf("[MQTT] Reconnecting to %s...", c.cfg.BrokerURL)
	})

	// Message handler
	opts.SetDefaultPublishHandler(func(client pahomqtt.Client, msg pahomqtt.Message) {
		if c.onMessage != nil {
			// Defensive copy of payload before passing to callback
			payload := make([]byte, len(msg.Payload()))
			copy(payload, msg.Payload())

			if msg.Retained() {
				debugf("[MQTT] Retained message: %s (%d bytes)", msg.Topic(), len(payload))
			}

			c.onMessage(Event{
				Topic:     msg.Topic(),
				Payload:   payload,
				Timestamp: time.Now(),
				Retained:  msg.Retained(),
			})
		}
	})

	// Keep-alive
	opts.SetKeepAlive(60 * time.Second)
	opts.SetPingTimeout(10 * time.Second)

	client := pahomqtt.NewClient(opts)
	c.mu.Lock()
	c.pahoClient = client
	c.mu.Unlock()

	// With ConnectRetry the token completes only once a broker accepts the
	// connection (or Disconnect aborts it), so waiting on it alone hung
	// gateway startup while the broker was down (H13). Wait briefly for the
	// first connection, then leave paho retrying in the background;
	// OnConnect subscribes when it comes up and Close stops it.
	token := client.Connect()
	timer := time.NewTimer(initialConnectWait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		// Stop the retry loop. Disconnect waits for the in-flight attempt
		// (up to connectRetryInterval), so don't hold the caller for it.
		go client.Disconnect(0)
		return ctx.Err()
	case <-token.Done():
		if err := token.Error(); err != nil {
			go client.Disconnect(0)
			return fmt.Errorf("mqtt connect: %w", err)
		}
	case <-timer.C:
		log.Printf("[MQTT] Broker %s not reachable yet; retrying in the background", c.cfg.BrokerURL)
	}

	return nil
}

// subscribeAll subscribes to all configured topics.
func (c *Client) subscribeAll(client pahomqtt.Client) {
	qos := byte(c.cfg.QoS)
	for _, topic := range c.cfg.Topics {
		token := client.Subscribe(topic, qos, nil)
		token.Wait()
		if token.Error() != nil {
			log.Printf("[MQTT] Failed to subscribe to %s: %v", topic, token.Error())
		} else {
			debugf("[MQTT] Subscribed to %s (QoS %d)", topic, qos)
		}
	}
}

// PublishResult holds the outcome of a publish operation.
type PublishResult struct {
	Topic       string
	QoS         byte
	Retained    bool
	PayloadSize int
	BrokerAck   bool // true when broker confirmed receipt (QoS >= 1)
}

// Publish sends a message to a topic and waits for broker acknowledgement.
func (c *Client) Publish(ctx context.Context, topic string, payload []byte, qos byte, retained bool) (*PublishResult, error) {
	conn := c.current()
	if conn == nil {
		return nil, fmt.Errorf("mqtt client not initialized")
	}
	if !conn.IsConnected() {
		return nil, fmt.Errorf("mqtt client not connected to broker")
	}

	// Force QoS 1 minimum for publish so we get broker ACK (PUBACK)
	if qos < 1 {
		qos = 1
	}

	debugf("[MQTT] Publishing to %s (QoS %d, retained=%v, %d bytes)", topic, qos, retained, len(payload))
	token := conn.Publish(topic, qos, retained, payload)

	done := make(chan struct{})
	go func() {
		token.Wait()
		close(done)
	}()

	select {
	case <-ctx.Done():
		log.Printf("[MQTT] Publish to %s cancelled: %v", topic, ctx.Err())
		return nil, ctx.Err()
	case <-done:
		if token.Error() != nil {
			log.Printf("[MQTT] Publish to %s failed: %v", topic, token.Error())
			return nil, token.Error()
		}
		debugf("[MQTT] Published to %s — broker ACK received (QoS %d)", topic, qos)
		return &PublishResult{
			Topic:       topic,
			QoS:         qos,
			Retained:    retained,
			PayloadSize: len(payload),
			BrokerAck:   true, // token.Wait() + no error = PUBACK received at QoS 1
		}, nil
	}
}

// IsConnected returns the current connection status.
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// Close disconnects the MQTT client.
func (c *Client) Close() {
	if conn := c.current(); conn != nil {
		conn.Disconnect(1000) // 1s grace
		c.mu.Lock()
		c.connected = false
		c.mu.Unlock()
		log.Println("[MQTT] Disconnected")
	}
}
