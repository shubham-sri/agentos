// Package pipe carries an agent's connections to the kernel over a container's
// stdin and stdout. The pipe container has no network. The agent joins its network
// namespace, so loopback, and this pipe behind it, is all the agent can reach.
package pipe

import (
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	APIPort   = 7070
	ProxyPort = 7071
	MaxConns  = 64

	kindReady = 'R'
	kindAPI   = 'A'
	kindProxy = 'P'
)

func muxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.EnableKeepAlive = false // the pipe closing is the signal; timers misfire after laptop sleep
	c.StreamOpenTimeout = 0
	c.ConnectionWriteTimeout = time.Minute
	c.LogOutput = io.Discard
	return c
}

type rwc struct {
	io.Reader
	io.WriteCloser
}

// Serve runs inside the pipe container until the kernel says goodbye. If the kernel
// crashes instead, Serve stays up with every connection refused: the agent depends
// on this container, and Podman can only clean up in the order agent, then pipe.
func Serve(in io.Reader, out io.WriteCloser) error {
	session, err := yamux.Client(rwc{in, out}, muxConfig())
	if err != nil {
		return err
	}
	slots := make(chan struct{}, MaxConns)
	for kind, addr := range map[byte]string{kindAPI: "127.0.0.1:7070", kindProxy: "127.0.0.1:7071"} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					time.Sleep(50 * time.Millisecond) // out of file handles: let some close
					continue
				}
				select {
				case slots <- struct{}{}:
					go func() {
						defer func() { <-slots }()
						forward(session, kind, c.(*net.TCPConn))
					}()
				default:
					c.Close()
				}
			}
		}()
	}
	ready, err := session.Open()
	if err != nil {
		return err
	}
	if _, err := ready.Write([]byte{kindReady}); err != nil {
		return err
	}
	if _, err := session.Accept(); err != nil {
		select {}
	}
	return nil
}

func forward(session *yamux.Session, kind byte, c *net.TCPConn) {
	defer c.Close()
	s, err := session.OpenStream()
	if err != nil {
		return
	}
	defer s.Close()
	if _, err := s.Write([]byte{kind}); err != nil {
		return
	}
	Splice(c, s)
}

// Splice copies both ways until both directions finish, or either one fails.
func Splice(a, b net.Conn) {
	done := make(chan error, 2)
	copyHalf := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if err == nil {
			err = closeWrite(dst)
		}
		done <- err
	}
	go copyHalf(a, b)
	go copyHalf(b, a)
	if <-done == nil {
		<-done
	}
	a.Close()
	b.Close()
}

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// Conn is one agent connection as the kernel sees it.
type Conn struct{ *yamux.Stream }

// CloseWrite ends our direction only; a yamux stream stays readable after Close.
func (c Conn) CloseWrite() error { return c.Stream.Close() }

// Close also unblocks any reader, which closing a yamux stream alone does not.
func (c Conn) Close() error {
	err := c.Stream.Close()
	c.Stream.SetReadDeadline(time.Now())
	return err
}

// Kernel is the kernel's end. API and Proxy are ordinary listeners.
type Kernel struct {
	API, Proxy net.Listener
	Ready      <-chan struct{}
	session    *yamux.Session
}

func NewKernel(in io.Reader, out io.WriteCloser) (*Kernel, error) {
	session, err := yamux.Server(rwc{in, out}, muxConfig())
	if err != nil {
		return nil, err
	}
	api, proxy, ready := newListener(session), newListener(session), make(chan struct{})
	go func() {
		var once sync.Once
		for {
			s, err := session.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				kind := []byte{0}
				s.SetReadDeadline(time.Now().Add(10 * time.Second))
				if _, err := io.ReadFull(s, kind); err != nil {
					s.Close()
					return
				}
				s.SetReadDeadline(time.Time{})
				switch kind[0] {
				case kindReady:
					once.Do(func() { close(ready) })
				case kindAPI:
					api.push(Conn{s})
				case kindProxy:
					proxy.push(Conn{s})
				default:
					s.Close()
				}
			}()
		}
	}()
	return &Kernel{api, proxy, ready, session}, nil
}

func (k *Kernel) Done() <-chan struct{} { return k.session.CloseChan() }

// Close tells the pipe container to exit.
func (k *Kernel) Close() error {
	if s, err := k.session.Open(); err == nil {
		s.Write([]byte{0})
		select {
		case <-k.session.CloseChan():
		case <-time.After(2 * time.Second):
		}
	}
	return k.session.Close()
}

type listener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
	sess   *yamux.Session
}

func newListener(s *yamux.Session) *listener {
	return &listener{conns: make(chan net.Conn), closed: make(chan struct{}), sess: s}
}

func (l *listener) push(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.closed:
		c.Close()
	case <-l.sess.CloseChan():
		c.Close()
	}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
	case <-l.sess.CloseChan():
	}
	return nil, net.ErrClosed
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *listener) Addr() net.Addr { return l.sess.Addr() }
