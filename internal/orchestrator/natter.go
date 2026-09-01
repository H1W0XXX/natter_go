package orchestrator

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"natter/internal/config"
	"natter/internal/forward"
	"natter/internal/keepalive"
	"natter/internal/status"
	"natter/internal/stun"
	"natter/internal/upnp"
)

// Natter is the core orchestrator: sets up port mapping, forwarding, keep-alive, and status updates.
type Natter struct {
	cfg        *config.Config
	logger     *zap.Logger
	stunClient *stun.Client
	statusMgr  *status.StatusManager
	interval   time.Duration

	tcpOpens []net.TCPAddr
	udpOpens []net.UDPAddr
	tcpFwds  []*forward.TCPForwarder
	udpFwds  []*forward.UDPForwarder
	bindIP   net.IP
}

type upnpMapping struct {
	protocol string
	port     int
}

const requiredMappingConfirmations = 2

type mappingStability struct {
	candidate      string
	confirmations  int
	published      string
	warnedUnstable bool
}

func (s *mappingStability) observe(outer string) (publish string, withdraw bool, changed bool) {
	if outer != s.candidate {
		changed = s.candidate != ""
		if s.published != "" && outer != s.published {
			withdraw = true
			s.published = ""
		}
		s.candidate = outer
		s.confirmations = 1
		return "", withdraw, changed
	}

	s.confirmations++
	if s.confirmations >= requiredMappingConfirmations && outer != s.published {
		s.published = outer
		s.warnedUnstable = false
		return outer, false, false
	}
	return "", false, false
}

// New creates a Natter instance with configuration and logger.
func New(cfg *config.Config, logger *zap.Logger) (*Natter, error) {
	// Initialize STUN client
	stunCli := stun.NewClient(cfg.StunServer.TCP, cfg.StunServer.UDP, time.Second, logger)
	// Initialize status manager
	sm, err := status.NewManager(cfg.StatusReport.StatusFile, cfg.StatusReport.Hook, logger)
	if err != nil {
		return nil, err
	}

	n := &Natter{
		cfg:        cfg,
		logger:     logger,
		stunClient: stunCli,
		statusMgr:  sm,
		interval:   time.Duration(cfg.Interval) * time.Second,
	}

	// Parse open ports
	for _, a := range cfg.OpenPort.TCP {
		h, p := splitAddr(a)
		n.tcpOpens = append(n.tcpOpens, net.TCPAddr{IP: net.ParseIP(h), Port: p})
	}
	for _, a := range cfg.OpenPort.UDP {
		h, p := splitAddr(a)
		n.udpOpens = append(n.udpOpens, net.UDPAddr{IP: net.ParseIP(h), Port: p})
	}

	// Prepare forwarders
	if len(cfg.OpenPort.TCP) == len(cfg.ForwardPort.TCP) {
		// 一一对应模式
		for i, target := range cfg.ForwardPort.TCP {
			listenAddr := cfg.OpenPort.TCP[i] // e.g. "0.0.0.0:33887"
			fwd := forward.NewTCPForwarder(listenAddr, target, logger)
			n.tcpFwds = append(n.tcpFwds, fwd)
		}
	} else {
		// 旧逻辑：监听目标端口
		for _, target := range cfg.ForwardPort.TCP {
			listenAddr := "0.0.0.0:" + portOf(target)
			fwd := forward.NewTCPForwarder(listenAddr, target, logger)
			n.tcpFwds = append(n.tcpFwds, fwd)
		}
	}

	udpTimeout := time.Duration(cfg.Interval*3) * time.Second
	if udpTimeout < 30*time.Second {
		udpTimeout = 30 * time.Second
	}
	if len(cfg.OpenPort.UDP) == len(cfg.ForwardPort.UDP) {
		for i, target := range cfg.ForwardPort.UDP {
			fwd := forward.NewUDPForwarder(cfg.OpenPort.UDP[i], target, udpTimeout, logger)
			n.udpFwds = append(n.udpFwds, fwd)
		}
	} else {
		for _, target := range cfg.ForwardPort.UDP {
			listenAddr := "0.0.0.0:" + portOf(target)
			fwd := forward.NewUDPForwarder(listenAddr, target, udpTimeout, logger)
			n.udpFwds = append(n.udpFwds, fwd)
		}
	}

	return n, nil
}

func portOf(addr string) string {
	idx := strings.LastIndex(addr, ":")
	return addr[idx+1:]
}

// Run starts UPnP mapping, status manager, forwarders, keep-alive, and STUN workers until context cancel.
func (n *Natter) Run(ctx context.Context) {
	if n.bindIP == nil || n.bindIP.IsUnspecified() {
		n.bindIP = n.getOutboundIP() // 建议换成固定 DNS，如 "119.29.29.29:53" 的探路实现
	}
	n.logger.Info("bind ip decided", zap.String("bind_ip", n.bindIP.String()))
	n.stunClient.SetBindIP(n.bindIP)

	// UPnP is only useful when the IGD itself owns a publicly routable address.
	// An AddPortMapping success on a router behind CGNAT opens only the first NAT
	// layer and must not be reported as a public endpoint.
	upnpTCP := make(map[int]bool)
	upnpUDP := make(map[int]bool)
	var createdMappings []upnpMapping
	var upnpExternalIP net.IP
	cli, err := upnp.Discover(n.logger)
	if err != nil {
		n.logger.Info("UPnP unavailable, skipping automatic port mapping", zap.Error(err))
	} else {
		upnpExternalIP, err = cli.ExternalIP()
		if err != nil {
			n.logger.Warn("UPnP external address query failed; not treating mappings as public", zap.Error(err))
		} else if !upnp.IsPublicExternalIP(upnpExternalIP) {
			n.logger.Warn("UPnP gateway has no publicly routable WAN address; upstream NAT/CGNAT cannot be opened by UPnP",
				zap.String("upnp_external_ip", upnpExternalIP.String()))
		} else {
			n.logger.Info("UPnP gateway owns a public WAN address", zap.String("external_ip", upnpExternalIP.String()))
		}

		if upnp.IsPublicExternalIP(upnpExternalIP) {
			for _, addr := range n.tcpOpens {
				// Determine actual inner IP (replace 0.0.0.0)
				innerIP := addr.IP.String()
				if addr.IP.IsUnspecified() {
					innerIP = n.bindIP.String()
				}
				// Add UPnP mapping: external and internal ports are the same
				if err := cli.AddTCP(addr.Port, addr.Port, innerIP, 0); err != nil {
					n.logger.Warn("UPnP AddTCP failed", zap.Int("port", addr.Port), zap.Error(err))
				} else {
					upnpTCP[addr.Port] = true
					createdMappings = append(createdMappings, upnpMapping{protocol: "TCP", port: addr.Port})
					n.statusMgr.Updates <- status.UpdateEvent{Protocol: "tcp", InnerAddr: fmt.Sprintf("%s:%d", innerIP, addr.Port), OuterAddr: fmt.Sprintf("%s:%d", upnpExternalIP, addr.Port), Source: "upnp"}
					n.logger.Info("UPnP TCP public endpoint ready", zap.String("inner", fmt.Sprintf("%s:%d", innerIP, addr.Port)), zap.String("outer", fmt.Sprintf("%s:%d", upnpExternalIP, addr.Port)))
				}
			}
			for _, addr := range n.udpOpens {
				// Determine actual inner IP (replace 0.0.0.0)
				innerIP := addr.IP.String()
				if addr.IP.IsUnspecified() {
					innerIP = n.bindIP.String()
				}
				// Add UPnP mapping for UDP
				if err := cli.AddUDP(addr.Port, addr.Port, innerIP, 0); err != nil {
					n.logger.Warn("UPnP AddUDP failed", zap.Int("port", addr.Port), zap.Error(err))
				} else {
					upnpUDP[addr.Port] = true
					createdMappings = append(createdMappings, upnpMapping{protocol: "UDP", port: addr.Port})
					n.statusMgr.Updates <- status.UpdateEvent{Protocol: "udp", InnerAddr: fmt.Sprintf("%s:%d", innerIP, addr.Port), OuterAddr: fmt.Sprintf("%s:%d", upnpExternalIP, addr.Port), Source: "upnp"}
					n.logger.Info("UPnP UDP public endpoint ready", zap.String("inner", fmt.Sprintf("%s:%d", innerIP, addr.Port)), zap.String("outer", fmt.Sprintf("%s:%d", upnpExternalIP, addr.Port)))
				}
			}
		}
	}
	defer func() {
		for _, mapping := range createdMappings {
			var deleteErr error
			if mapping.protocol == "TCP" {
				deleteErr = cli.DeleteTCP(mapping.port)
			} else {
				deleteErr = cli.DeleteUDP(mapping.port)
			}
			if deleteErr != nil {
				n.logger.Warn("UPnP mapping cleanup failed", zap.String("protocol", mapping.protocol), zap.Int("port", mapping.port), zap.Error(deleteErr))
			}
		}
	}()

	// Start status manager
	go n.statusMgr.Run(ctx)

	// Start forwarders
	for _, fw := range n.tcpFwds {
		if err := fw.Start(ctx); err != nil {
			n.logger.Warn("TCP forwarder start failed", zap.Error(err))
		}
	}
	for _, fw := range n.udpFwds {
		_, portText, splitErr := net.SplitHostPort(fw.ListenAddr)
		port, parseErr := strconv.Atoi(portText)
		if splitErr != nil || parseErr != nil || !upnpUDP[port] {
			n.logger.Warn("UDP forwarder skipped because no usable UPnP public mapping is active", zap.String("listen", fw.ListenAddr))
			continue
		}
		if err := fw.Start(ctx); err != nil {
			n.logger.Warn("UDP forwarder start failed", zap.Error(err))
		}
	}

	// Open port tasks: keep-alive + mapping detection
	for _, a := range n.tcpOpens {
		addr := a // ✅ 复制一份，避免 &addr 指向同一个循环变量
		if upnpTCP[addr.Port] {
			continue
		}
		// keepalive 绑定到“真实本地 IP:监听端口”
		laddr := &net.TCPAddr{IP: n.bindIP, Port: addr.Port}
		go keepalive.TCPKeepAlive(ctx, laddr, n.cfg.KeepAlive, n.interval, n.logger)
		go n.runWorker(ctx, "tcp", &addr)
	}
	for _, a := range n.udpOpens {
		// Listen for UDP Keep-Alive
		addr := a
		if upnpUDP[addr.Port] {
			continue
		}
		pc, err := net.ListenPacket("udp", addr.String())
		if err != nil {
			n.logger.Warn("UDP listen failed", zap.Error(err))
		} else {
			go keepalive.UDPKeepAlive(ctx, pc, n.cfg.KeepAlive, addr.Port, n.interval, n.logger)
		}
		// Run STUN worker
		go n.runWorker(ctx, "udp", &addr)
	}

	// Block until context done
	<-ctx.Done()
	n.logger.Info("Natter shutting down")
}

// runWorker polls STUN for mapping and pushes updates.
func (n *Natter) runWorker(ctx context.Context, proto string, addr net.Addr) {
	inner := formatInner(addr, n.getOutboundIP())
	var stability mappingStability
	for {
		var outer string
		var err error
		if proto == "tcp" {
			res, e := n.stunClient.GetTCPMapping(addr.(*net.TCPAddr).Port)
			err = e
			if err == nil {
				outer = fmt.Sprintf("%s:%d", res.ExternalIP, res.ExternalPort)
			}
		} else {
			res, e := n.stunClient.GetUDPMapping(addr.(*net.UDPAddr).Port)
			err = e
			if err == nil {
				outer = fmt.Sprintf("%s:%d", res.ExternalIP, res.ExternalPort)
			}
		}
		if err != nil {
			n.logger.Debug("STUN mapping failed", zap.String("proto", proto), zap.Error(err))
		} else {
			publish, withdraw, changed := stability.observe(outer)
			if withdraw {
				n.statusMgr.Updates <- status.UpdateEvent{Protocol: proto, InnerAddr: inner, Source: "stun", Remove: true}
			}
			if changed {
				if !stability.warnedUnstable {
					n.logger.Warn("STUN mapping is unstable; not publishing it as a reachable endpoint",
						zap.String("protocol", proto), zap.String("inner", inner), zap.String("latest_outer", outer),
						zap.String("hint", "symmetric NAT or CGNAT is likely"))
					stability.warnedUnstable = true
				} else {
					n.logger.Debug("STUN mapping changed again", zap.String("protocol", proto), zap.String("inner", inner), zap.String("latest_outer", outer))
				}
			}
			if publish != "" {
				n.statusMgr.Updates <- status.UpdateEvent{Protocol: proto, InnerAddr: inner, OuterAddr: publish, Source: "stun"}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.interval):
		}
	}
}

// getOutboundIP returns the machine's preferred outbound IP.
func (n *Natter) getOutboundIP() net.IP {
	// 用 IPv4 目的地址探路，强制走 IPv4 路径
	c, err := net.Dial("udp4", "119.29.29.29:53") // 或 "1.1.1.1:53"
	if err != nil {
		return net.IPv4(127, 0, 0, 1)
	}
	defer c.Close()
	ip := c.LocalAddr().(*net.UDPAddr).IP.To4()
	if ip == nil {
		return net.IPv4(127, 0, 0, 1)
	}
	return ip
}

// formatInner formats the inner address, replacing 0.0.0.0 with actual IP.
func formatInner(addr net.Addr, outboundIP net.IP) string {
	s := addr.String()
	if strings.HasPrefix(s, "0.0.0.0:") {
		parts := strings.Split(s, ":")
		return fmt.Sprintf("%s:%s", outboundIP.String(), parts[1])
	}
	return s
}

// splitAddr splits "host:port" into host and port int.
func splitAddr(a string) (string, int) {
	p := strings.LastIndex(a, ":")
	h := a[:p]
	pi, _ := strconv.Atoi(a[p+1:])
	return h, pi
}
