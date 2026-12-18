package dns

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	"github.com/canonical/lxd/shared/api"
	"github.com/canonical/lxd/shared/logger"
)

// transferMessageSize leaves room below dns.MaxMsgSize for the header, question and TSIG.
const transferMessageSize = 32 * 1024

type dnsHandler struct {
	server *Server
	mu     sync.Mutex
}

// rcodeReply returns a DNS response with the given response code.
func rcodeReply(r *dns.Msg, rcode int) *dns.Msg {
	m := new(dns.Msg)
	m.SetRcode(r, rcode)
	return m
}

// ServeDNS handles each DNS request.
func (d *dnsHandler) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	messages := d.reply(w, r)

	// Written without holding d.mu, as a client that does not read its answer would otherwise block every other query.
	for _, m := range messages {
		err := w.WriteMsg(m)
		if err != nil {
			logger.Error("Cannot write message", logger.Ctx{"err": err})

			// The connection may be left with a partial message.
			_ = w.Close()
			return
		}

		// Only the first message is signed with the full TSIG variables.
		w.TsigTimersOnly(true)
	}
}

// reply builds the response messages to a DNS request.
func (d *dnsHandler) reply(w dns.ResponseWriter, r *dns.Msg) []*dns.Msg {
	// Don't allow concurrent queries.
	d.mu.Lock()
	defer d.mu.Unlock()

	// Check if we're ready to serve queries.
	if d.server.zoneRetriever == nil {
		return []*dns.Msg{rcodeReply(r, dns.RcodeServerFailure)}
	}

	// Only allow a single request.
	if len(r.Question) != 1 {
		return []*dns.Msg{rcodeReply(r, dns.RcodeServerFailure)}
	}

	// Check that it's a supported request type.
	if r.Question[0].Qtype != dns.TypeAXFR && r.Question[0].Qtype != dns.TypeIXFR && r.Question[0].Qtype != dns.TypeSOA {
		return []*dns.Msg{rcodeReply(r, dns.RcodeNotImplemented)}
	}

	// Extract the request information.
	name := strings.TrimSuffix(r.Question[0].Name, ".")
	ip, _, err := net.SplitHostPort(w.RemoteAddr().String())
	if err != nil {
		return []*dns.Msg{rcodeReply(r, dns.RcodeServerFailure)}
	}

	// Prepare the response.
	m := new(dns.Msg)
	m.SetReply(r)
	m.Authoritative = true

	// Load the zone.
	zone, err := d.server.zoneRetriever(name, r.Question[0].Qtype != dns.TypeSOA)
	if err != nil {
		// On failure, return NXDOMAIN.
		return []*dns.Msg{rcodeReply(r, dns.RcodeNameError)}
	}

	tsig := r.IsTsig()
	tsigOK := w.TsigStatus() == nil

	// Check access.
	if !d.isAllowed(zone.Info, ip, tsig, tsigOK) {
		// On auth failure, return NXDOMAIN to avoid information leaks.
		return []*dns.Msg{rcodeReply(r, dns.RcodeNameError)}
	}

	// A DNS message cannot exceed 64 KiB, so spread the records over as many messages as needed.
	messages := []*dns.Msg{m}
	size := 0

	zoneRR := dns.NewZoneParser(strings.NewReader(zone.Content), "", "")
	for {
		rr, ok := zoneRR.Next()
		if !ok {
			err := zoneRR.Err()
			if err != nil {
				logger.Errorf("Bad DNS record in zone %q: %v", name, err)
				return []*dns.Msg{rcodeReply(r, dns.RcodeFormatError)}
			}

			break
		}

		rrSize := dns.Len(rr)
		if len(m.Answer) > 0 && size+rrSize > transferMessageSize {
			m = new(dns.Msg)
			m.SetReply(r)
			m.Authoritative = true
			messages = append(messages, m)
			size = 0
		}

		m.Answer = append(m.Answer, rr)
		size += rrSize
	}

	// Only TCP can carry several messages, have UDP clients retry over it.
	_, isUDP := w.RemoteAddr().(*net.UDPAddr)
	if isUDP && len(messages) > 1 {
		messages = messages[:1]
		messages[0].Answer = nil
		messages[0].Truncated = true
	}

	if tsig != nil && tsigOK {
		for _, m := range messages {
			m.SetTsig(tsig.Hdr.Name, tsig.Algorithm, 300, time.Now().Unix())
		}
	}

	return messages
}

func (d *dnsHandler) isAllowed(zone api.NetworkZone, ip string, tsig *dns.TSIG, tsigStatus bool) bool {
	type peer struct {
		address string
		key     string
	}

	// Build a list of peers.
	peers := map[string]*peer{}
	for k, v := range zone.Config {
		suffix, found := strings.CutPrefix(k, "peers.")
		if !found {
			continue
		}

		// Extract the fields.
		peerName, field, found := strings.Cut(suffix, ".")
		if !found {
			continue
		}

		if peers[peerName] == nil {
			peers[peerName] = &peer{}
		}

		// Populate peer configuration fields (address, key) based on the last part of the key.
		switch field {
		case "address":
			peers[peerName].address = v
		case "key":
			peers[peerName].key = v
		}
	}

	// Validate access.
	for peerName, peer := range peers {
		peerKeyName := fmt.Sprintf("%s_%s.", zone.Name, peerName)

		if peer.address != "" && ip != peer.address {
			// Bad IP address.
			continue
		}

		if peer.key != "" && (tsig == nil || !tsigStatus) {
			// Missing or invalid TSIG.
			continue
		}

		if peer.key != "" && tsig.Hdr.Name != peerKeyName {
			// Bad key name (valid TSIG but potentially for another domain).
			continue
		}

		// We have a trusted peer.
		return true
	}

	return false
}
