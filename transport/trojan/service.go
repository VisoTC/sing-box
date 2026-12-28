package trojan

import (
	"context"
	"encoding/binary"
	"net"
	"sync"

	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/rw"
)

type Handler interface {
	N.TCPConnectionHandlerEx
	N.UDPConnectionHandlerEx
}

type Service[K comparable] struct {
	mu              sync.Mutex
	sessions        map[*managedConn[K]]K
	keys            map[[56]byte]K
	handler         Handler
	fallbackHandler N.TCPConnectionHandlerEx
	logger          logger.ContextLogger
}

func NewService[K comparable](handler Handler, fallbackHandler N.TCPConnectionHandlerEx, logger logger.ContextLogger) *Service[K] {
	return &Service[K]{
		keys:            make(map[[56]byte]K),
		handler:         handler,
		fallbackHandler: fallbackHandler,
		logger:          logger,
	}
}

var ErrUserExists = E.New("user already exists")

func (s *Service[K]) UpdateUsers(userList []K, passwordList []string) error {
	users := make(map[K]struct{})
	keys := make(map[[56]byte]K)
	for i, user := range userList {
		if _, loaded := users[user]; loaded {
			return ErrUserExists
		}
		key := Key(passwordList[i])
		if oldUser, loaded := keys[key]; loaded {
			return E.Extend(ErrUserExists, "password used by ", oldUser)
		}
		users[user] = struct{}{}
		keys[key] = user
	}
	s.replace(keys, users, false)
	return nil
}

// ReplaceManaged publishes both generations together. Entries are keyed by
// stable identity so deleting a user closes only that user's outer sockets.
func (s *Service[K]) ReplaceManaged(ids []K, passwords, pending []string) error {
	if len(ids) != len(passwords) || len(ids) != len(pending) {
		return E.New("invalid credential set")
	}
	users := make(map[K]struct{}, len(ids))
	keys := make(map[[56]byte]K, len(ids))
	for i, id := range ids {
		if _, exists := users[id]; exists || passwords[i] == "" {
			return ErrUserExists
		}
		for _, password := range []string{passwords[i], pending[i]} {
			if password == "" {
				continue
			}
			key := Key(password)
			if _, exists := keys[key]; exists {
				return ErrUserExists
			}
			keys[key] = id
			users[id] = struct{}{}
		}
	}
	s.replace(keys, users, true)
	return nil
}

func (s *Service[K]) replace(keys map[[56]byte]K, users map[K]struct{}, managed bool) {
	var revoked []*managedConn[K]
	s.mu.Lock()
	if managed && s.sessions == nil {
		s.sessions = make(map[*managedConn[K]]K)
	}
	s.keys = keys
	for conn, user := range s.sessions {
		if _, ok := users[user]; !ok {
			revoked = append(revoked, conn)
		}
	}
	s.mu.Unlock()
	for _, conn := range revoked {
		_ = conn.Close()
	}
}

type managedConn[K comparable] struct {
	net.Conn
	owner *Service[K]
}

func (c *managedConn[K]) Close() error {
	c.owner.mu.Lock()
	delete(c.owner.sessions, c)
	c.owner.mu.Unlock()
	return c.Conn.Close()
}

func (s *Service[K]) authenticate(key [56]byte, conn net.Conn) (K, bool, net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.keys[key]
	if ok && s.sessions != nil {
		tracked := &managedConn[K]{Conn: conn, owner: s}
		s.sessions[tracked] = user
		conn = tracked
	}
	return user, ok, conn
}

func (s *Service[K]) NewConnection(ctx context.Context, conn net.Conn, source M.Socksaddr, onClose N.CloseHandlerFunc) (result error) {
	var key [KeyLength]byte
	n, err := conn.Read(key[:])
	if err != nil {
		return err
	} else if n != KeyLength {
		return s.fallback(ctx, conn, source, key[:n], E.New("bad request size"), onClose)
	}

	user, loaded, conn := s.authenticate(key, conn)
	if loaded {
		if tracked, ok := conn.(*managedConn[K]); ok {
			defer func() {
				if result != nil {
					_ = tracked.Close()
				}
			}()
		}
		ctx = auth.ContextWithUser(ctx, user)
	} else {
		return s.fallback(ctx, conn, source, key[:], E.New("bad request"), onClose)
	}

	err = rw.SkipN(conn, 2)
	if err != nil {
		return E.Cause(err, "skip crlf")
	}

	var command byte
	err = binary.Read(conn, binary.BigEndian, &command)
	if err != nil {
		return E.Cause(err, "read command")
	}

	switch command {
	case CommandTCP, CommandUDP, CommandMux:
	default:
		return E.New("unknown command ", command)
	}

	// var destination M.Socksaddr
	destination, err := M.SocksaddrSerializer.ReadAddrPort(conn)
	if err != nil {
		return E.Cause(err, "read destination")
	}

	err = rw.SkipN(conn, 2)
	if err != nil {
		return E.Cause(err, "skip crlf")
	}

	switch command {
	case CommandTCP:
		s.handler.NewConnectionEx(ctx, conn, source, destination, onClose)
	case CommandUDP:
		s.handler.NewPacketConnectionEx(ctx, &PacketConn{Conn: conn}, source, destination, onClose)
	// case CommandMux:
	default:
		return HandleMuxConnection(ctx, conn, source, s.handler, s.logger, onClose)
	}
	return nil
}

func (s *Service[K]) fallback(ctx context.Context, conn net.Conn, source M.Socksaddr, header []byte, err error, onClose N.CloseHandlerFunc) error {
	if s.fallbackHandler == nil {
		return E.Extend(err, "fallback disabled")
	}
	conn = bufio.NewCachedConn(conn, buf.As(header).ToOwned())
	s.fallbackHandler.NewConnectionEx(ctx, conn, source, M.Socksaddr{}, onClose)
	return nil
}

type PacketConn struct {
	net.Conn
	readWaitOptions N.ReadWaitOptions
}

func (c *PacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	return ReadPacket(c.Conn, buffer)
}

func (c *PacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	return WritePacket(c.Conn, buffer, destination)
}

func (c *PacketConn) FrontHeadroom() int {
	return M.MaxSocksaddrLength + 4
}

func (c *PacketConn) NeedAdditionalReadDeadline() bool {
	return true
}

func (c *PacketConn) Upstream() any {
	return c.Conn
}
