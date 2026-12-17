// Package checkout communicates with local quote and funding workers. It has no exchange credentials.
package checkout

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"time"

	pc "github.com/dujiao-next/internal/modules/procurement/contract"
)

type Client struct{ Socket string }

func (c Client) Preview(ctx context.Context, req pc.TopupPreviewRequest) (pc.TopupQuote, error) {
	var quote pc.TopupQuote
	err := c.call(ctx, req, &quote)
	return quote, err
}

func (c Client) Credit(ctx context.Context, req pc.CreditCheck) (pc.CreditStatus, error) {
	var result pc.CreditStatus
	req.Action = "status"
	err := c.call(ctx, req, &result)
	return result, err
}

func (c Client) Fund(ctx context.Context, req pc.FundingRequest) (pc.FundingResult, error) {
	var result pc.FundingResult
	err := c.call(ctx, req, &result)
	return result, err
}

func (c Client) call(ctx context.Context, req, reply any) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(150 * time.Second)
	}
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	if err = json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(conn, 2048)).Decode(reply)
}

func (c Client) Overview(ctx context.Context) (map[string]string, error) {
	var result map[string]string
	err := c.call(ctx, map[string]string{"action": "overview"}, &result)
	return result, err
}
