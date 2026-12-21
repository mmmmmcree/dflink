package discovery

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"dflink/internal/crypto"
)

// ScanSubnetForPeer scans active local /24 IPv4 subnets concurrently for a TLS endpoint
// whose certificate fingerprint matches targetFingerprints.
func ScanSubnetForPeer(
	ctx context.Context,
	id *crypto.Identity,
	targetFingerprints map[string]struct{},
	controlPort int,
	concurrency int,
) (addr string, fingerprint string, err error) {
	if len(targetFingerprints) == 0 {
		return "", "", errors.New("no target fingerprints specified")
	}
	if concurrency <= 0 {
		concurrency = 64
	}
	ifaces, err := ActiveIPv4Interfaces()
	if err != nil || len(ifaces) == 0 {
		return "", "", fmt.Errorf("no active IPv4 interfaces for scan")
	}

	seen := make(map[string]struct{})
	var candidates []string
	for _, iface := range ifaces {
		base := iface.IP.To4()
		if base == nil {
			continue
		}
		self := base.String()
		ones, bits := iface.Mask.Size()
		if bits == 32 && ones >= 24 && ones < 32 {
			// Scan exact subnet size for /24 or smaller.
			hostCount := uint32(1) << (32 - ones)
			netAddr := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
			netAddr &^= hostCount - 1
			for h := uint32(1); h < hostCount-1; h++ {
				a := netAddr + h
				ip := fmt.Sprintf("%d.%d.%d.%d", byte(a>>24), byte(a>>16), byte(a>>8), byte(a))
				if ip == self {
					continue
				}
				if _, ok := seen[ip]; !ok {
					seen[ip] = struct{}{}
					candidates = append(candidates, fmt.Sprintf("%s:%d", ip, controlPort))
				}
			}
		} else {
			prefix := fmt.Sprintf("%d.%d.%d.", base[0], base[1], base[2])
			for i := 1; i <= 254; i++ {
				ip := fmt.Sprintf("%s%d", prefix, i)
				if ip == self {
					continue
				}
				if _, ok := seen[ip]; !ok {
					seen[ip] = struct{}{}
					candidates = append(candidates, fmt.Sprintf("%s:%d", ip, controlPort))
				}
			}
		}
	}

	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan string, len(candidates))
	for _, c := range candidates {
		jobs <- c
	}
	close(jobs)

	tlsCfg := crypto.MasterTLSConfig(id, targetFingerprints)
	type foundResult struct {
		addr string
		fp   string
	}
	foundCh := make(chan foundResult, 1)

	var wg sync.WaitGroup
	dialer := &net.Dialer{Timeout: 400 * time.Millisecond}
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for cand := range jobs {
				if scanCtx.Err() != nil {
					return
				}
				raw, err := dialer.DialContext(scanCtx, "tcp4", cand)
				if err != nil {
					continue
				}
				tc := tls.Client(raw, tlsCfg)
				hctx, hcancel := context.WithTimeout(scanCtx, 700*time.Millisecond)
				err = tc.HandshakeContext(hctx)
				hcancel()
				if err != nil {
					_ = tc.Close()
					continue
				}
				_, _, fp, err := crypto.PeerCertInfo(tc)
				_ = tc.Close()
				if err != nil {
					continue
				}
				select {
				case foundCh <- foundResult{addr: cand, fp: fp}:
					cancel()
				default:
				}
				return
			}
		}()
	}

	go func() {
		wg.Wait()
		close(foundCh)
	}()

	res, ok := <-foundCh
	if !ok {
		return "", "", errors.New("peer not found on local /24 subnet")
	}
	return res.addr, res.fp, nil
}
