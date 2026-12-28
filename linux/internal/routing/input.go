package routing

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func NormalizeInput(text string) (string, error) {
	fail := func() (string, error) { return "", &Failure{"invalid_domain"} }
	input := strings.TrimSpace(text)
	if !strings.Contains(input, "://") {
		input = "https://" + input
	}
	uri, err := url.Parse(input)
	if err != nil || uri.Scheme == "" || uri.Host == "" || uri.User != nil || strings.ContainsAny(uri.Host, "%@") {
		return fail()
	}
	parts := strings.Split(uri.Host, ":")
	if len(parts) > 2 {
		return fail()
	}
	if len(parts) == 2 {
		port, err := strconv.Atoi(parts[1])
		if err != nil || port < 1 || port > 65535 {
			return fail()
		}
	}
	host := strings.TrimPrefix(strings.ToLower(parts[0]), "www.")
	host = norm.NFC.String(host)
	if !utf8.ValidString(host) || utf8.RuneCountInString(host) > 253 {
		return fail()
	}
	labels := strings.Split(host, ".")
	for i, part := range labels {
		ascii, err := asciiLabel(part)
		if err != nil {
			return fail()
		}
		labels[i] = ascii
	}
	host = strings.Join(labels, ".")
	if err := validateDomain(host, true, false); err != nil {
		return fail()
	}
	return host, nil
}

// Encode a Unicode DNS label with the RFC 3492 Bootstring parameters.
func asciiLabel(label string) (string, error) {
	fail := func() (string, error) { return "", &Failure{"invalid_domain"} }
	if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
		return fail()
	}
	input := []rune(label)
	output := make([]byte, 0, len(label))
	for _, r := range input {
		if r < 128 {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return fail()
			}
			output = append(output, byte(r))
		} else if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) {
			return fail()
		}
	}
	if len(output) == len(input) {
		return label, nil
	}
	basic := len(output)
	if basic > 0 {
		output = append(output, '-')
	}
	n, delta, bias, handled := int64(128), int64(0), int64(72), basic
	adapt := func(delta, points int64, first bool) int64 {
		if first {
			delta /= 700
		} else {
			delta /= 2
		}
		delta += delta / points
		k := int64(0)
		for delta > 455 {
			delta /= 35
			k += 36
		}
		return k + 36*delta/(delta+38)
	}
	digit := func(value int64) byte {
		if value < 26 {
			return byte('a' + value)
		}
		return byte('0' + value - 26)
	}
	for handled < len(input) {
		m := int64(utf8.MaxRune + 1)
		for _, r := range input {
			if int64(r) >= n && int64(r) < m {
				m = int64(r)
			}
		}
		delta += (m - n) * int64(handled+1)
		n = m
		for _, r := range input {
			if int64(r) < n {
				delta++
			}
			if int64(r) != n {
				continue
			}
			q := delta
			for k := int64(36); ; k += 36 {
				t := k - bias
				if t < 1 {
					t = 1
				} else if t > 26 {
					t = 26
				}
				if q < t {
					break
				}
				output = append(output, digit(t+(q-t)%(36-t)))
				q = (q - t) / (36 - t)
			}
			output = append(output, digit(q))
			bias = adapt(delta, int64(handled+1), handled == basic)
			delta = 0
			handled++
		}
		delta++
		n++
	}
	return "xn--" + string(output), nil
}
