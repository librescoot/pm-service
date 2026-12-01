package inhibitor

import (
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"sync"
	"syscall"
)

type InhibitorType string

const (
	TypeBlock       InhibitorType = "block"
	TypeDelay       InhibitorType = "delay"
	TypeSuspendOnly InhibitorType = "suspend-only" // Blocks suspend but not hibernate/poweroff/reboot
	// Blocks like TypeBlock, but yields to automatic last-ditch hibernation,
	// which exists to protect the auxiliary battery from deep discharge.
	TypeBlockExceptLastDitch InhibitorType = "block-except-last-ditch"
)

type Inhibitor struct {
	Who     string
	What    string
	Why     string
	Type    InhibitorType
	Conn    net.Conn
	redisID string // non-empty for inhibitors synced from Redis
}

type Manager struct {
	logger           *log.Logger
	socketPath       string
	listener         net.Listener
	mutex            sync.RWMutex
	inhibitors       map[net.Conn]*Inhibitor
	manualInhibitors []*Inhibitor
	onChange         func()
}

func NewManager(logger *log.Logger, socketPath string, onChange func()) (*Manager, error) {
	if _, err := os.Stat(socketPath); err == nil {
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("failed to remove existing socket: %v", err)
		}
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create socket: %v", err)
	}

	manager := &Manager{
		logger:     logger,
		socketPath: socketPath,
		listener:   listener,
		inhibitors: make(map[net.Conn]*Inhibitor),
		onChange:   onChange,
	}

	go manager.acceptConnections()

	return manager, nil
}

func (m *Manager) acceptConnections() {
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			if opErr, ok := err.(*net.OpError); ok {
				if syscallErr, ok := opErr.Err.(*os.SyscallError); ok {
					if syscallErr.Err == syscall.EINVAL {
						return
					}
				}
				if opErr.Err.Error() == "use of closed network connection" {
					return
				}
			}
			m.logger.Printf("Failed to accept connection: %v", err)
			continue
		}

		go m.handleConnection(conn)
	}
}

func (m *Manager) handleConnection(conn net.Conn) {
	inhibitor := &Inhibitor{
		Who:  "connection-based",
		What: "connection-based",
		Why:  "connection-based",
		Type: TypeBlock,
		Conn: conn,
	}

	m.mutex.Lock()
	m.inhibitors[conn] = inhibitor
	m.mutex.Unlock()
	defer func() {
		m.mutex.Lock()
		delete(m.inhibitors, conn)
		m.mutex.Unlock()
		if m.onChange != nil {
			m.onChange()
		}
		if err := conn.Close(); err != nil {
			m.logger.Printf("Failed to close inhibitor connection: %v", err)
		}
	}()

	// The client may start its protected work as soon as it receives the ACK.
	if _, err := conn.Write([]byte{0}); err != nil {
		m.logger.Printf("Failed to send acknowledgment: %v", err)
		return
	}

	// Connection-based inhibitors are anonymous and high-churn (e.g.
	// battery-service opens one per NFC write), so we don't log each
	// connect/disconnect. Their effect is still visible via onChange ->
	// power-manager:busy-services. Named inhibitors log in Add/RemoveInhibitor.
	if m.onChange != nil {
		m.onChange()
	}

	buf := make([]byte, 1)
	for {
		_, err := conn.Read(buf)
		if err != nil {
			break
		}
	}
}

func (m *Manager) AddInhibitor(who, what, why string, inhibitType InhibitorType) *Inhibitor {
	inhibitor := &Inhibitor{
		Who:  who,
		What: what,
		Why:  why,
		Type: inhibitType,
	}

	m.mutex.Lock()
	m.manualInhibitors = append(m.manualInhibitors, inhibitor)
	m.mutex.Unlock()

	m.logger.Printf("Added inhibitor: %s (%s) by %s for %s", what, string(inhibitType), who, why)
	if m.onChange != nil {
		m.onChange()
	}

	return inhibitor
}

func (m *Manager) RemoveInhibitor(inhibitor *Inhibitor) {
	m.mutex.Lock()
	if inhibitor.Conn != nil {
		delete(m.inhibitors, inhibitor.Conn)
	} else {
		for i, inh := range m.manualInhibitors {
			if inh == inhibitor {
				m.manualInhibitors = slices.Delete(m.manualInhibitors, i, i+1)
				break
			}
		}
	}
	m.mutex.Unlock()

	m.logger.Printf("Removed inhibitor: %s (%s) by %s", inhibitor.What, string(inhibitor.Type), inhibitor.Who)
	if m.onChange != nil {
		m.onChange()
	}
}

func (m *Manager) GetInhibitors() []*Inhibitor {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	inhibitors := make([]*Inhibitor, 0, len(m.inhibitors)+len(m.manualInhibitors))
	for _, inhibitor := range m.inhibitors {
		inhibitors = append(inhibitors, inhibitor)
	}
	inhibitors = append(inhibitors, m.manualInhibitors...)

	return inhibitors
}

func IsHibernatePath(target string) bool {
	switch target {
	case "hibernate", "hibernate-manual", "hibernate-timer", "hibernate-for", "reboot":
		return true
	}
	return false
}

// Blocks reports whether the inhibitor holds back a transition to target.
func (inh *Inhibitor) Blocks(target string, automaticLastDitch bool) bool {
	switch inh.Type {
	case TypeBlock:
		return true
	case TypeSuspendOnly:
		return !IsHibernatePath(target)
	case TypeBlockExceptLastDitch:
		return !automaticLastDitch
	}
	return false
}

func (m *Manager) HasBlockingInhibitors(targetPowerState string, automaticLastDitch bool) bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	for _, inh := range m.inhibitors {
		if inh.Blocks(targetPowerState, automaticLastDitch) {
			return true
		}
	}
	for _, inh := range m.manualInhibitors {
		if inh.Blocks(targetPowerState, automaticLastDitch) {
			return true
		}
	}

	return false
}

func (m *Manager) Close() error {
	if err := m.listener.Close(); err != nil {
		return fmt.Errorf("failed to close listener: %v", err)
	}

	m.mutex.Lock()
	for conn := range m.inhibitors {
		if err := conn.Close(); err != nil {
			m.logger.Printf("Failed to close inhibitor connection: %v", err)
		}
	}
	m.inhibitors = make(map[net.Conn]*Inhibitor)
	m.mutex.Unlock()

	if err := os.Remove(m.socketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove socket file: %v", err)
	}

	return nil
}
