package services

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"broll-rs/pkg/models"
)

const maxMediaBytes = 2 << 30

var (
	mediaID            = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,199}$`)
	youtubeID          = regexp.MustCompile(`^[a-zA-Z0-9_-]{11}$`)
	sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")
)

func downloadURL(clip models.LibraryVideo) (string, error) {
	providerID, ok := strings.CutPrefix(clip.ID, clip.Source+"_")
	if !ok || !mediaID.MatchString(providerID) {
		return "", errors.New("invalid provider clip ID")
	}
	switch clip.Source {
	case "youtube":
		if !youtubeID.MatchString(providerID) {
			return "", errors.New("invalid YouTube clip ID")
		}
		return "https://www.youtube.com/watch?v=" + providerID, nil
	case "archive":
		return "https://archive.org/download/" + url.PathEscape(providerID), nil
	case "pexels", "pixabay":
		if clip.OriginalURL != nil {
			return *clip.OriginalURL, nil
		}
	}
	return "", errors.New("no supported media destination")
}

func mediaClient(source string) *http.Client {
	check := func(u *url.URL) bool {
		if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
			return false
		}
		host := strings.ToLower(u.Hostname())
		switch source {
		case "archive":
			return host == "archive.org" || strings.HasSuffix(host, ".archive.org")
		case "pexels":
			return host == "videos.pexels.com" || host == "player.vimeo.com"
		case "pixabay":
			return host == "cdn.pixabay.com" || host == "videos.pixabay.com"
		default:
			return false
		}
	}
	transport := &http.Transport{
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			dialer := net.Dialer{Timeout: 10 * time.Second}
			for _, resolved := range ips {
				ip := resolved.Unmap()
				if !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedAddressSpace.Contains(ip) {
					continue
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, errors.New("no reachable public media address")
		},
	}
	return &http.Client{
		Transport: mediaTransport{transport, check},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 8 {
				return errors.New("too many media redirects")
			}
			return nil
		},
	}
}

type mediaTransport struct {
	transport http.RoundTripper
	allowed   func(*url.URL) bool
}

func (t mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.allowed(req.URL) {
		return nil, errors.New("unapproved media destination")
	}
	return t.transport.RoundTrip(req)
}
