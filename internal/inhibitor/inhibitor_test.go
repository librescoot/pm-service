package inhibitor

import (
	"io"
	"log"
	"net"
	"testing"
)

type ackCheckingConn struct {
	net.Conn
	write func([]byte) (int, error)
}

func (c ackCheckingConn) Write(p []byte) (int, error) { return c.write(p) }

func TestRegisterBeforeAcknowledgment(t *testing.T) {
	for _, failAck := range []bool{false, true} {
		m := &Manager{logger: log.New(io.Discard, "", 0), inhibitors: make(map[net.Conn]*Inhibitor)}
		server, client := net.Pipe()
		_ = client.Close()
		conn := ackCheckingConn{Conn: server, write: func(p []byte) (int, error) {
			if !m.HasBlockingInhibitors("suspend", false) || !m.HasBlockingInhibitors("hibernate", true) {
				t.Error("ACK sent before the inhibitor was registered")
			}
			if failAck {
				return 0, io.ErrClosedPipe
			}
			return len(p), nil
		}}
		m.handleConnection(&conn)
		if m.HasBlockingInhibitors("suspend", false) {
			t.Errorf("connection leaked an inhibitor (failed ACK: %v)", failAck)
		}
	}
}

func TestHibernateTargetInhibitorMatrix(t *testing.T) {
	for _, target := range []string{"hibernate", "hibernate-manual", "hibernate-timer", "hibernate-for", "reboot", "suspend", "run", "unknown"} {
		for _, kind := range []InhibitorType{TypeBlock, TypeSuspendOnly, TypeBlockExceptLastDitch, TypeDelay} {
			for _, lastDitch := range []bool{false, true} {
				for _, connectionBased := range []bool{false, true} {
					m := &Manager{logger: log.New(io.Discard, "", 0)}
					inh := &Inhibitor{Type: kind}
					if connectionBased {
						m.inhibitors = map[net.Conn]*Inhibitor{nil: inh}
					} else {
						m.manualInhibitors = []*Inhibitor{inh}
					}
					want := kind == TypeBlock ||
						(kind == TypeSuspendOnly && !IsHibernatePath(target)) ||
						(kind == TypeBlockExceptLastDitch && !lastDitch)
					if got := m.HasBlockingInhibitors(target, lastDitch); got != want {
						t.Errorf("target=%s kind=%s lastDitch=%v connections=%v got=%v want=%v", target, kind, lastDitch, connectionBased, got, want)
					}
				}
			}
		}
	}
}
