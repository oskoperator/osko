package alertmanager

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	amconfig "github.com/prometheus/alertmanager/config"
	"gopkg.in/yaml.v3"
)

// InvalidError is a mistake in the user's objects, as opposed to a failure to
// read them.
type InvalidError string

func (e InvalidError) Error() string { return string(e) }

func invalidf(format string, args ...any) error {
	return InvalidError(fmt.Sprintf(format, args...))
}

// SecretFunc returns the value of a key of a Secret.
type SecretFunc func(name, key string) (string, error)

// Config is the spec of a Prometheus Operator AlertmanagerConfig. It is decoded
// strictly and only when used: a field without support is an error, but only for
// those who need the part it is in.
type Config struct {
	// Prefix keeps receiver names of different AlertmanagerConfigs apart.
	Prefix string
	Secret SecretFunc

	route        json.RawMessage
	receivers    map[string]json.RawMessage
	inhibitRules json.RawMessage
	unsupported  []string
}

// ParseConfig splits the spec of an AlertmanagerConfig into its parts.
func ParseConfig(spec map[string]any, prefix string, secret SecretFunc) (*Config, error) {
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var parts map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, err
	}

	config := &Config{Prefix: prefix, Secret: secret, receivers: map[string]json.RawMessage{}}
	for name, part := range parts {
		switch name {
		case "route":
			config.route = part
		case "inhibitRules":
			config.inhibitRules = part
		case "receivers":
			var receivers []json.RawMessage
			if err := json.Unmarshal(part, &receivers); err != nil {
				return nil, invalidf("receivers: %v", err)
			}
			for _, receiver := range receivers {
				var named struct {
					Name string `json:"name"`
				}
				if err := json.Unmarshal(receiver, &named); err != nil {
					return nil, invalidf("receivers: %v", err)
				}
				config.receivers[named.Name] = receiver
			}
		default:
			config.unsupported = append(config.unsupported, name)
		}
	}
	return config, nil
}

// Receiver is a receiver in Alertmanager's format, with its credentials.
type Receiver struct {
	Name      string            `json:"name" yaml:"name"`
	PagerDuty []pagerDutyConfig `json:"pagerdutyConfigs" yaml:"pagerduty_configs,omitempty"`
	Slack     []slackConfig     `json:"slackConfigs" yaml:"slack_configs,omitempty"`
	Webhook   []webhookConfig   `json:"webhookConfigs" yaml:"webhook_configs,omitempty"`
}

type secretKey struct {
	Name     string `json:"name"`
	Key      string `json:"key"`
	Optional *bool  `json:"optional"`
}

type pagerDutyConfig struct {
	SendResolved *bool      `json:"sendResolved" yaml:"send_resolved,omitempty"`
	RoutingRef   *secretKey `json:"routingKey" yaml:"-"`
	RoutingKey   string     `json:"-" yaml:"routing_key,omitempty"`
	ServiceRef   *secretKey `json:"serviceKey" yaml:"-"`
	ServiceKey   string     `json:"-" yaml:"service_key,omitempty"`
	URL          string     `json:"url" yaml:"url,omitempty"`
	Client       string     `json:"client" yaml:"client,omitempty"`
	ClientURL    string     `json:"clientURL" yaml:"client_url,omitempty"`
	Description  string     `json:"description" yaml:"description,omitempty"`
	Severity     string     `json:"severity" yaml:"severity,omitempty"`
	Class        string     `json:"class" yaml:"class,omitempty"`
	Group        string     `json:"group" yaml:"group,omitempty"`
	Component    string     `json:"component" yaml:"component,omitempty"`
	DetailList   []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"details" yaml:"-"`
	Details map[string]string `json:"-" yaml:"details,omitempty"`
}

type webhookConfig struct {
	SendResolved *bool      `json:"sendResolved" yaml:"send_resolved,omitempty"`
	URLRef       *secretKey `json:"urlSecret" yaml:"-"`
	URL          string     `json:"url" yaml:"url,omitempty"`
	MaxAlerts    int        `json:"maxAlerts" yaml:"max_alerts,omitempty"`
}

type slackConfig struct {
	SendResolved *bool      `json:"sendResolved" yaml:"send_resolved,omitempty"`
	APIRef       *secretKey `json:"apiURL" yaml:"-"`
	APIURL       string     `json:"-" yaml:"api_url,omitempty"`
	Channel      string     `json:"channel" yaml:"channel,omitempty"`
	Username     string     `json:"username" yaml:"username,omitempty"`
	Color        string     `json:"color" yaml:"color,omitempty"`
	Title        string     `json:"title" yaml:"title,omitempty"`
	TitleLink    string     `json:"titleLink" yaml:"title_link,omitempty"`
	Pretext      string     `json:"pretext" yaml:"pretext,omitempty"`
	Text         string     `json:"text" yaml:"text,omitempty"`
	Footer       string     `json:"footer" yaml:"footer,omitempty"`
	Fallback     string     `json:"fallback" yaml:"fallback,omitempty"`
	CallbackID   string     `json:"callbackId" yaml:"callback_id,omitempty"`
	IconEmoji    string     `json:"iconEmoji" yaml:"icon_emoji,omitempty"`
	IconURL      string     `json:"iconURL" yaml:"icon_url,omitempty"`
	ShortFields  bool       `json:"shortFields" yaml:"short_fields,omitempty"`
	LinkNames    bool       `json:"linkNames" yaml:"link_names,omitempty"`
	MrkdwnIn     []string   `json:"mrkdwnIn" yaml:"mrkdwn_in,omitempty"`
	Fields       []struct {
		Title string `json:"title" yaml:"title"`
		Value string `json:"value" yaml:"value"`
		Short *bool  `json:"short" yaml:"short,omitempty"`
	} `json:"fields" yaml:"fields,omitempty"`
}

// Receiver converts one receiver and checks that Alertmanager accepts it, so that
// a broken one cannot spoil the configuration of the whole tenant.
func (c *Config) Receiver(name string) (*Receiver, error) {
	raw, ok := c.receivers[name]
	if !ok {
		return nil, invalidf("%s has no receiver %q", c.Prefix, name)
	}
	receiver := &Receiver{}
	if err := decodeStrict(raw, receiver); err != nil {
		return nil, invalidf("%s: receiver %q: %v", c.Prefix, name, err)
	}
	receiver.Name = c.receiverName(name)

	var secrets []string
	resolve := func(ref *secretKey, into *string) error {
		if ref == nil {
			return nil
		}
		value, err := c.Secret(ref.Name, ref.Key)
		if err != nil {
			return err
		}
		secrets = append(secrets, value)
		*into = value
		return nil
	}
	for i := range receiver.PagerDuty {
		pd := &receiver.PagerDuty[i]
		if err := resolve(pd.RoutingRef, &pd.RoutingKey); err != nil {
			return nil, err
		}
		if err := resolve(pd.ServiceRef, &pd.ServiceKey); err != nil {
			return nil, err
		}
		for _, detail := range pd.DetailList {
			if pd.Details == nil {
				pd.Details = map[string]string{}
			}
			pd.Details[detail.Key] = detail.Value
		}
	}
	for i := range receiver.Slack {
		if err := resolve(receiver.Slack[i].APIRef, &receiver.Slack[i].APIURL); err != nil {
			return nil, err
		}
	}
	for i := range receiver.Webhook {
		if err := resolve(receiver.Webhook[i].URLRef, &receiver.Webhook[i].URL); err != nil {
			return nil, err
		}
	}

	if err := check(amConfig{Route: &route{Receiver: receiver.Name}, Receivers: []Receiver{*receiver}}); err != nil {
		return nil, invalidf("%s: receiver %q: %s", c.Prefix, name, redact(err.Error(), secrets))
	}
	return receiver, nil
}

// Raw returns a receiver as it is written in the AlertmanagerConfig.
func (c *Config) Raw(name string) (map[string]any, error) {
	raw, ok := c.receivers[name]
	if !ok {
		return nil, invalidf("%s has no receiver %q", c.Prefix, name)
	}
	var receiver map[string]any
	err := json.Unmarshal(raw, &receiver)
	return receiver, err
}

func (c *Config) receiverName(name string) string { return c.Prefix + "/" + name }

// redact keeps credentials, such as a mistyped webhook URL, out of messages that
// end up in a status.
func redact(message string, secrets []string) string {
	for _, secret := range secrets {
		quoted := strconv.Quote(secret)
		message = strings.ReplaceAll(message, quoted[1:len(quoted)-1], "<secret>")
		message = strings.ReplaceAll(message, secret, "<secret>")
	}
	return message
}

func decodeStrict(raw json.RawMessage, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

// check runs Alertmanager's own validation.
func check(config amConfig) error {
	out, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	_, err = amconfig.Load(string(out))
	return err
}
