package sshpool

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

type Target struct {
	User    string
	Address string
}

func ParseTarget(value, userOverride string) (Target, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return Target{}, errors.New("target is required")
	}

	user := strings.TrimSpace(userOverride)
	host := value
	if at := strings.LastIndex(value, "@"); at >= 0 {
		if user == "" {
			user = value[:at]
		}
		host = value[at+1:]
	}
	if user == "" {
		return Target{}, errors.New("SSH user is required; use user@host or --user")
	}
	if host == "" {
		return Target{}, errors.New("SSH host is required")
	}

	address, err := withDefaultPort(host)
	if err != nil {
		return Target{}, err
	}
	return Target{User: user, Address: address}, nil
}

func withDefaultPort(host string) (string, error) {
	if parsedHost, port, err := net.SplitHostPort(host); err == nil {
		if parsedHost == "" {
			return "", errors.New("SSH host is empty")
		}
		if err := validatePort(port); err != nil {
			return "", err
		}
		return net.JoinHostPort(parsedHost, port), nil
	}

	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		inner := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		if net.ParseIP(inner) == nil {
			return "", fmt.Errorf("invalid IPv6 host %q", host)
		}
		return net.JoinHostPort(inner, "22"), nil
	}
	if strings.Count(host, ":") > 1 {
		if net.ParseIP(host) == nil {
			return "", fmt.Errorf("invalid SSH host %q", host)
		}
		return net.JoinHostPort(host, "22"), nil
	}
	if strings.Contains(host, ":") {
		return "", fmt.Errorf("invalid SSH address %q", host)
	}
	return net.JoinHostPort(host, "22"), nil
}

func validatePort(port string) error {
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return fmt.Errorf("invalid SSH port %q", port)
	}
	return nil
}
