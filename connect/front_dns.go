package connect

// The zone's edge role on the front's public sockets (sidecar DESIGN §12.6's
// dnsedge block and Placement, §19.5's W9 and dns edges; owner decisions 808
// to 810; QD-1458's first answer). dnsedge runs in connect's process
// (dnsedge.go), and connect-alt, the front, owns every lb_alt interface's
// public 53 with no proxy in front, so dnsedge's RRL sees resolvers' own
// addresses:
//
//   - udp 53 and 4053, the whodis sockets: each group's one decode53
//     translation keeps a TXT question under the route table's whodis tlds for
//     WhoDis, and hands every other well-formed query to dnsedge's admission
//     (connect's PacketTranslationSettings.DnsOtherHandler), which never blocks
//     the decoder: a bounded queue, a query past it dropped and counted, its
//     workers answering to the query's source through one of the group's
//     sockets (frontWhodisReplyConn). A name under a served root is dnsedge's,
//     any other answers REFUSED, and a datagram that is no query is dropped.
//     Nothing moves to 4053 and nothing else binds 53;
//   - tcp 53, listen.dns_port, which the route file names only while
//     services.yml's lb.lb_alt_dns_tcp is on: the dns sockets, dnsedge's alone.
//     Each accepted connection is tracked as every public tcp connection is,
//     so the drain waits for it and the forced close cuts it, and dnsedge
//     admits it under dns.yml's tcp caps and answers it query by query. The
//     drain closes the dns listeners, as it closes the http servers', since no
//     new flow reaches a draining generation. With no dnsedge, sidecar.yml's
//     switch off, a dns socket closes each connection at once and counts it:
//     the port is the role's, and nothing else answers there.
//
// With no dnsedge, the switch off, the decoder's handler stays nil, so a whodis
// socket drops every query that is not WhoDis's, as before owner decision 808.
//
// A served root under one of the route table's whodis tlds, or over one, a tld
// equal to a root included, fails the front's start, so a deploy reverts
// rather than send the zone's queries to WhoDis or WhoDis's to the zone
// (§12.6). connect checks the roots against its trusted listener's tlds as
// dnsedge starts (checkConnectDnsEdgeRoots), and the front, whose tlds come
// from its route file, against its own at its start.
//
// Counters carry an interface and a family, never an address (I-13).

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/prometheus/client_golang/prometheus"
)

// What the front needs of the zone's edge role. *connectDnsEdge satisfies it,
// and tests use a fake.
type frontDnsEdge interface {
	// the zone's served roots, as dns.yml names them
	Roots() []string
	// the decode53 translation's handler for the queries that are not
	// WhoDis's, answering each on conn (dnshost.EdgeHost.DnsOtherHandler)
	DnsOtherHandler(conn net.PacketConn) func(query []byte, addr net.Addr)
	// answers tcp 53 on listener until it closes or the role closes
	// (dnshost.EdgeHost.Serve)
	ServeTcp(listener net.Listener) error
}

var _ frontDnsEdge = (*connectDnsEdge)(nil)

// Connections a public dns socket closed at once, since no dnsedge runs in the
// block.
var frontDnsRefusedCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "front_dns_refused_total",
		Help:      "TCP connections the public lb_alt dns sockets (tcp 53, W9) closed at once because the block runs no dnsedge, by interface and address family",
	},
	[]string{"interface", "family"},
)

func init() {
	prometheus.MustRegister(frontDnsRefusedCounter)
}

// Hands the zone's edge role the front's dns queries from its start: every
// whodis group's queries that are not WhoDis's, and every dns socket's
// connections. Called before start, at most once; nil leaves dnsedge off.
func (self *frontServer) setDnsEdge(dnsEdge frontDnsEdge) {
	self.dnsEdge = dnsEdge
}

// Refuses a served root under or over one of the route table's whodis tlds
// while dnsedge runs: the front's start check (§12.6). Nil with no dnsedge.
func (self *frontServer) checkDnsEdgeRoots() error {
	if self.dnsEdge == nil {
		return nil
	}
	if err := checkConnectDnsEdgeRoots(self.dnsEdge.Roots(), self.routeTable.Front.WhodisTlds); err != nil {
		return fmt.Errorf("the lb_alt front's whodis tlds: %w", err)
	}
	return nil
}

// One bound public dns listener, tcp 53's.
type frontDnsRun struct {
	frontServer *frontServer
	socket      *frontSocket
	listener    net.Listener
}

// Binds one dns socket.
func (self *frontServer) openDnsSocket(socket *frontSocket) (*frontDnsRun, error) {
	listen := self.settings.Listen
	if listen == nil {
		listen = listenFront
	}
	listener, err := listen(socket.key.network(), socket.key.bindAddress())
	if err != nil {
		// a non-nil result is the front's to close, even with an error
		if listener != nil {
			listener.Close()
		}
		return nil, err
	}
	if listener == nil {
		return nil, errors.New("the listen returned no listener")
	}
	return &frontDnsRun{
		frontServer: self,
		socket:      socket,
		listener:    listener,
	}, nil
}

// Serves the listener until it is lost, the drain begins or the front stops:
// each connection tracked and handed to dnsedge, or, with no dnsedge, closed at
// once and counted.
func (self *frontDnsRun) serve() error {
	// the drain, or the front's close or cancel, closes the listener, as the
	// http servers' Shutdown and Close close theirs; the connections already
	// accepted are dnsedge's to finish, and the forced close's to cut
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-self.frontServer.drainStarted:
		case <-self.frontServer.ctx.Done():
		case <-stop:
			return
		}
		self.listener.Close()
	}()
	listener := &frontTrackedListener{
		Listener:    self.listener,
		frontServer: self.frontServer,
	}
	if dnsEdge := self.frontServer.dnsEdge; dnsEdge != nil {
		return dnsEdge.ServeTcp(listener)
	}
	refused := frontDnsRefusedCounter.WithLabelValues(self.socket.key.interfaceName, self.socket.key.family)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		refused.Inc()
		conn.Close()
	}
}

// The drain closes the listener from serve, once drainStarted closes.
func (self *frontDnsRun) beginDrain(drainCtx context.Context) {
}

// Closes the listener. Accepted connections are not the run's: they outlive
// it, tracked by the front server.
func (self *frontDnsRun) close() {
	self.listener.Close()
}
