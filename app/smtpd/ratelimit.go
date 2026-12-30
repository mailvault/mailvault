package smtpd

import (
	"time"

	"github.com/guilhermebr/gox/pkg/ratelimit"
)

type limiter struct{ *ratelimit.Limiter }

// A disabled listener accepts a zero burst in the SMTP configuration.
func newLimiter(perMinute, burst int, opts ...ratelimit.Option) (*limiter, error) {
	if perMinute <= 0 {
		burst = 1
	}
	l, err := ratelimit.New(ratelimit.Per(perMinute, time.Minute), burst, opts...)
	if err != nil {
		return nil, err
	}
	return &limiter{l}, nil
}

func (l *limiter) allow(ip string) bool {
	ok, _ := l.Allow(ip)
	return ok
}
