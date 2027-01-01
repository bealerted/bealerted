package channels

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	amazonsns "github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
	commoncfg "github.com/prometheus/common/config"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/delivery"
)

type sns struct {
	alertmanager.SNS
	client aws.HTTPClient
}

// The limits of https://docs.aws.amazon.com/sns/latest/api/API_Publish.html.
const (
	maxSNS        = 256 << 10
	maxSNSPhone   = 1600
	maxSNSSubject = 99
)

func newSNS(c alertmanager.SNS) (sender, error) {
	if !c.UseAWSHTTPClient && os.Getenv("AWS_CA_BUNDLE") == "" {
		client, err := commoncfg.NewClientFromConfig(*c.HTTP, "notification")
		return sns{c, client}, err
	}
	// Only the client of AWS can add the certificates of its configuration.
	tls, err := commoncfg.NewTLSConfig(&c.HTTP.TLSConfig)
	if err != nil {
		return nil, err
	}
	return sns{c, awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.TLSClientConfig = tls
		if proxy := c.HTTP.Proxy(); proxy != nil {
			t.Proxy, t.ProxyConnectHeader = proxy, c.HTTP.GetProxyConnectHeader()
		}
	})}, nil
}

func (c sns) prepare(m *message) (attempt, error) {
	input := &amazonsns.PublishInput{MessageAttributes: map[string]snstypes.MessageAttributeValue{}}
	attribute := func(name, value string) {
		input.MessageAttributes[name] = snstypes.MessageAttributeValue{DataType: aws.String("String"), StringValue: aws.String(value)}
	}
	for name, value := range c.Attributes {
		// Amazon refuses the whole message if one of them is empty, such as a label that the alerts do not share.
		if name, value = m.text(name), m.text(value); name != "" && value != "" {
			attribute(name, value)
		}
	}
	limit := maxSNS
	switch {
	case c.TopicARN != "":
		input.TopicArn = aws.String(m.text(c.TopicARN))
		if strings.HasSuffix(*input.TopicArn, ".fifo") {
			input.MessageGroupId, input.MessageDeduplicationId = aws.String(m.groupID()), aws.String(snsID(m))
		}
	case c.PhoneNumber != "":
		input.PhoneNumber = aws.String(m.text(c.PhoneNumber))
		limit = maxSNSPhone
	default:
		input.TargetArn = aws.String(m.text(c.TargetARN))
	}
	text := m.text(c.Message)
	input.Message = aws.String(m.shortenBytes("message", text, limit))
	if *input.Message != text {
		attribute("truncated", "true")
	}
	// Amazon refuses the message if its subject is too long or has several lines.
	if subject := strings.Join(strings.Fields(m.text(c.Subject)), " "); subject != "" {
		input.Subject = aws.String(m.shorten("subject", subject, maxSNSSubject))
	}
	to := m.text(c.APIURL)
	if u, err := url.Parse(to); to != "" && (err != nil || u.Host == "") {
		return nil, errAddress
	}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
		defer cancel()
		// The configuration is read again each time, as its files may change.
		config, err := c.config(ctx)
		if err != nil {
			return &unsent{snsError(ctx, err)}
		}
		// Before the message, so that the errors below are only about the message.
		if _, err := config.Credentials.Retrieve(ctx); err != nil {
			return &unsent{snsError(ctx, err)}
		}
		_, err = amazonsns.NewFromConfig(config, func(o *amazonsns.Options) {
			if to != "" {
				o.BaseEndpoint = aws.String(to)
			}
		}).Publish(ctx, input)
		// Accepted, even if the answer cannot be read: another attempt would send it twice.
		if response := (*awshttp.ResponseError)(nil); errors.As(err, &response) && response.HTTPStatusCode()/100 == 2 {
			return nil
		}
		return snsError(ctx, err)
	}, nil
}

// snsID identifies a notification for the topics that remove duplicates: only another
// attempt, or another instance, sends the same state of the alerts.
func snsID(m *message) string {
	hash := sha256.New()
	_, _ = fmt.Fprintln(hash, m.GroupKey)
	for _, a := range m.data.Alerts {
		_, _ = fmt.Fprintln(hash, a.Fingerprint, a.Status, a.StartsAt.UnixNano())
	}
	if m.Summary != nil { // Its alerts do not tell everything.
		_, _ = fmt.Fprintln(hash, m.text(textMessage))
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func (c sns) config(ctx context.Context) (aws.Config, error) {
	options := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithHTTPClient(c.client),
		// There are already new attempts.
		awsconfig.WithRetryer(func() aws.Retryer { return aws.NopRetryer{} }),
	}
	if c.AWS.Region != "" {
		options = append(options, awsconfig.WithRegion(c.AWS.Region))
	}
	if c.AWS.Profile != "" {
		options = append(options, awsconfig.WithSharedConfigProfile(c.AWS.Profile))
	}
	if c.AWS.AccessKey != "" {
		options = append(options, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(c.AWS.AccessKey, string(c.AWS.SecretKey), "")))
	}
	config, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return config, err
	}
	config.HTTPClient = wholeBody{config.HTTPClient}
	if config.Region == "" {
		return config, permanent(errors.New("the region is missing: set region in sigv4, or AWS_REGION"))
	}
	if c.AWS.RoleARN != "" {
		client := sts.NewFromConfig(config, func(o *sts.Options) {
			if c.AWS.UseFIPSSTSEndpoint {
				o.EndpointOptions.UseFIPSEndpoint = aws.FIPSEndpointStateEnabled
			}
		})
		config.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(client, c.AWS.RoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = c.AWS.SessionName
			if c.AWS.ExternalID != "" {
				o.ExternalID = aws.String(c.AWS.ExternalID)
			}
			for name, value := range c.AWS.Tags {
				o.Tags = append(o.Tags, ststypes.Tag{Key: aws.String(name), Value: aws.String(value)})
			}
		}))
	}
	return config, nil
}

// wholeBody gives its own copy of the body to each request. AWS closes the body as soon as the
// answer starts, sometimes while net/http still reads it, which then closes the connection
// before the end of the answer.
type wholeBody struct{ aws.HTTPClient }

func (c wholeBody) Do(r *http.Request) (*http.Response, error) {
	if r.Body != nil && r.Body != http.NoBody {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r = r.WithContext(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return c.HTTPClient.Do(r)
}

// snsError makes an error of AWS shorter, without the address.
func snsError(ctx context.Context, err error) error {
	var (
		answer   smithy.APIError
		response *awshttp.ResponseError
	)
	switch {
	case err == nil:
		return nil
	case errors.As(err, &answer):
		f := &failure{error: fmt.Errorf("refused by AWS: %s: %s", answer.ErrorCode(), cmp.Or(answer.ErrorMessage(), "no reason"))}
		throttled := retry.ThrottleErrorCode{Codes: retry.DefaultThrottleErrorCodes}.IsErrorThrottle(err) == aws.TrueTernary
		if errors.As(err, &response) {
			f.permanent = !throttled && !delivery.Temporary(response.HTTPStatusCode())
			f.after = retryAfter(response.Response.Header)
			f.uncertain = !throttled && response.HTTPStatusCode()/100 == 5 && response.HTTPStatusCode() != http.StatusServiceUnavailable
		}
		return f
	}
	var network *net.OpError
	notReached := errors.As(err, &network) && network.Op == "dial"
	if err = (poster{timeout: attemptTimeout}).explain(ctx, err); notReached {
		return &unsent{err}
	}
	return err
}
