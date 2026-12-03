package client

import (
	"context"

	"github.com/go-resty/resty/v2"
)

type observerKey struct{}

// ObserveResponses returns a copy of ctx whose requests report every HTTP
// response, retried attempts included, to observe with the size of its
// body in bytes.
func ObserveResponses(ctx context.Context, observe func(bodyBytes int)) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

func reportResponse(_ *resty.Client, resp *resty.Response) error {
	if resp == nil || resp.Request == nil {
		return nil
	}
	if observe, ok := resp.Request.Context().Value(observerKey{}).(func(int)); ok {
		observe(len(resp.Body()))
	}
	return nil
}
