package probe

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

type pingProber struct{}

func (pingProber) Measure(ctx context.Context, req model.ProbeRequest) model.Outcome {
	ip, zone, v6, err := requestTarget(req)
	if err != nil {
		return model.Outcome{Infra: true, ErrorDetail: err.Error()}
	}
	n := req.Samples
	if n < 1 {
		n = 1
	}
	results, infra := runSamples(ctx, n, req.Spacing, req.Timeout, func(sctx context.Context) sampleResult {
		return pingOne(sctx, ip, zone, v6, req.PayloadSize)
	})
	if ctx.Err() != nil {
		return model.Outcome{Infra: true, ErrorDetail: ctx.Err().Error()}
	}
	return collectOutcome(results, infra, req.Host)
}

func openICMP(v6 bool) (*icmp.PacketConn, bool, int, error) {
	if v6 {
		if c, err := icmp.ListenPacket("udp6", "::"); err == nil {
			return c, false, 58, nil
		} else {
			raw, rerr := icmp.ListenPacket("ip6:ipv6-icmp", "::")
			if rerr == nil {
				return raw, true, 58, nil
			}
			return nil, false, 58, fmt.Errorf("open ICMPv6 socket: unprivileged: %v; raw: %v", err, rerr)
		}
	}
	if c, err := icmp.ListenPacket("udp4", "0.0.0.0"); err == nil {
		return c, false, 1, nil
	} else {
		raw, rerr := icmp.ListenPacket("ip4:icmp", "0.0.0.0")
		if rerr == nil {
			return raw, true, 1, nil
		}
		return nil, false, 1, fmt.Errorf("open ICMPv4 socket: unprivileged: %v; raw: %v", err, rerr)
	}
}

func pingOne(ctx context.Context, ip net.IP, zone string, v6 bool, payloadSize int) sampleResult {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(2 * time.Second)
	}
	if payloadSize < 16 {
		payloadSize = 16
	}
	payload := make([]byte, payloadSize)
	if _, err := rand.Read(payload); err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("generate ICMP payload: %v", err)}
	}
	var seqBytes [2]byte
	var idBytes [2]byte
	if _, err := rand.Read(seqBytes[:]); err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("generate ICMP sequence: %v", err)}
	}
	if _, err := rand.Read(idBytes[:]); err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("generate ICMP identifier: %v", err)}
	}
	nonce := payload[:16]
	seq := int(binary.BigEndian.Uint16(seqBytes[:]))
	id := int(binary.BigEndian.Uint16(idBytes[:]))

	conn, raw, proto, err := openICMP(v6)
	if err != nil {
		return sampleResult{infra: true, detail: err.Error()}
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	msgType := icmp.Type(ipv4.ICMPTypeEcho)
	replyType := icmp.Type(ipv4.ICMPTypeEchoReply)
	writeAddr := net.Addr(&net.UDPAddr{IP: ip, Zone: zone})
	if v6 {
		msgType = ipv6.ICMPTypeEchoRequest
		replyType = ipv6.ICMPTypeEchoReply
		writeAddr = &net.UDPAddr{IP: ip, Zone: zone}
	}
	if raw {
		writeAddr = &net.IPAddr{IP: ip, Zone: zone}
	}
	packet, err := (&icmp.Message{
		Type: msgType,
		Code: 0,
		Body: &icmp.Echo{ID: id, Seq: seq, Data: payload},
	}).Marshal(nil)
	if err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("marshal ICMP echo: %v", err)}
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return sampleResult{infra: true, detail: fmt.Sprintf("set ICMP write deadline: %v", err)}
	}
	start := time.Now()
	_, err = conn.WriteTo(packet, writeAddr)
	if err != nil {
		if ctx.Err() != nil {
			return sampleResult{errCode: "canceled", infra: true, detail: ctx.Err().Error()}
		}
		code, infra := classifyNetError(err)
		return sampleResult{attempted: true, errCode: code, infra: infra, detail: err.Error()}
	}
	res := sampleResult{attempted: true}
	buf := make([]byte, 2048)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			res.infra = true
			res.detail = fmt.Sprintf("set ICMP read deadline: %v", err)
			return res
		}
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				res.errCode = "canceled"
				res.infra = true
				res.detail = ctx.Err().Error()
				return res
			}
			code, infra := classifyNetError(err)
			res.errCode = code
			res.infra = infra
			res.detail = err.Error()
			return res
		}
		if !addrMatches(from, ip) {
			continue
		}
		parsed, err := icmp.ParseMessage(proto, buf[:n])
		if err != nil || parsed.Type != replyType {
			continue
		}
		echo, ok := parsed.Body.(*icmp.Echo)
		if !ok || echo.Seq != seq || len(echo.Data) < len(nonce) || !bytes.Equal(echo.Data[:len(nonce)], nonce) {
			continue
		}
		rtt := time.Since(start)
		if rtt < 0 {
			rtt = 0
		}
		res.ok = true
		res.rtt = rtt
		res.errCode = ""
		return res
	}
}

func addrMatches(a net.Addr, target net.IP) bool {
	var ip net.IP
	switch v := a.(type) {
	case *net.IPAddr:
		ip = v.IP
	case *net.UDPAddr:
		ip = v.IP
	case *net.TCPAddr:
		ip = v.IP
	}
	return ip != nil && ip.Equal(target)
}
