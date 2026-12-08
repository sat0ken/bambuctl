package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"regexp"
	"strconv"
	"time"
)

// Bambu Lab printers serve their SD card over implicit FTPS on port 990
// (user "bblp", password = the LAN access code).
//
// The data channel is the fragile part. Most models want it TLS-protected
// (PROT P) and reuse the control connection's TLS session. A1 / A1 mini
// firmwares vary: some hang or fail on a protected data channel but accept a
// clear one (PROT C). The client therefore supports both, and upload() tries
// TLS first and falls back to clear.

// Ports are variables only so tests can point them at a fake printer.
var ftpsPort = "990"

// dataMode selects how the FTP data channel is protected.
type dataMode int

const (
	dataTLS   dataMode = iota // PROT P
	dataClear                 // PROT C
)

func (m dataMode) String() string {
	if m == dataClear {
		return "PROT C(平文)"
	}
	return "PROT P(TLS)"
}

// ftpError is a negative reply from the server.
type ftpError struct {
	Code int
	Msg  string
}

func (e *ftpError) Error() string { return fmt.Sprintf("FTP %d %s", e.Code, e.Msg) }

// connectError means the control connection could not be opened at all.
type connectError struct{ err error }

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

// isAuthError reports whether the login was refused.
func isAuthError(err error) bool {
	var fe *ftpError
	return errors.As(err, &fe) && (fe.Code == 530 || fe.Code == 331 || fe.Code == 332)
}

// retryable reports whether another data mode might succeed where this
// attempt failed: not when the printer is unreachable or the code is wrong.
func retryable(err error) bool {
	var ce *connectError
	return !isAuthError(err) && !errors.As(err, &ce)
}

type ftpsClient struct {
	host    string
	raw     net.Conn
	conn    *textproto.Conn
	tlsConf *tls.Config
	mode    dataMode
	timeout time.Duration
}

func newTLSConfig(host string) *tls.Config {
	return &tls.Config{
		// The printer presents a certificate signed by Bambu's private CA and
		// named after its serial number, so it cannot be checked against an IP
		// address. Bambu Studio and bambuddy skip verification as well.
		InsecureSkipVerify: true,
		// ServerName is also the session cache key, so the data channel (a new
		// port on the same host) finds the control channel's session.
		ServerName:         host,
		ClientSessionCache: tls.NewLRUClientSessionCache(8),
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS12,
	}
}

// dialFTPS connects, logs in and selects the data channel protection.
func dialFTPS(host, port, password string, mode dataMode, timeout time.Duration) (*ftpsClient, error) {
	tlsConf := newTLSConfig(host)
	d := &net.Dialer{Timeout: timeout}
	raw, err := tls.DialWithDialer(d, "tcp", net.JoinHostPort(host, port), tlsConf)
	if err != nil {
		return nil, &connectError{fmt.Errorf("FTPS(%s)に接続できません: %w", port, err)}
	}
	c := &ftpsClient{host: host, raw: raw, conn: textproto.NewConn(raw), tlsConf: tlsConf, mode: mode, timeout: timeout}
	if err := c.login(password); err != nil {
		c.raw.Close()
		return nil, err
	}
	return c, nil
}

func (c *ftpsClient) login(password string) error {
	if _, err := c.read(220); err != nil {
		return fmt.Errorf("FTPSの挨拶を受け取れません: %w", err)
	}
	code, msg, err := c.cmd(-1, "USER bblp")
	if err != nil {
		return err
	}
	if code == 331 {
		if _, _, err = c.cmd(230, "PASS %s", password); err != nil {
			return fmt.Errorf("FTPSのログインに失敗(アクセスコードを確認してください): %w", err)
		}
	} else if code != 230 {
		return &ftpError{code, msg}
	}
	if _, _, err := c.cmd(200, "PBSZ 0"); err != nil {
		return err
	}
	prot := "P"
	if c.mode == dataClear {
		prot = "C"
	}
	if _, _, err := c.cmd(200, "PROT %s", prot); err != nil {
		return err
	}
	_, _, err = c.cmd(200, "TYPE I")
	return err
}

// read reads one (possibly multi-line) reply. expect < 0 accepts any code;
// otherwise a code outside expect's class (e.g. 2xx for 226) is an error.
func (c *ftpsClient) read(expect int) (int, error) {
	code, _, err := c.readMsg(expect)
	return code, err
}

func (c *ftpsClient) readMsg(expect int) (int, string, error) {
	c.raw.SetReadDeadline(time.Now().Add(c.timeout))
	code, msg, err := c.conn.ReadResponse(0)
	if err != nil {
		return code, msg, err
	}
	if code >= 400 {
		return code, msg, &ftpError{code, msg}
	}
	if expect >= 0 && code/100 != expect/100 {
		return code, msg, &ftpError{code, msg}
	}
	return code, msg, nil
}

func (c *ftpsClient) cmd(expect int, format string, args ...any) (int, string, error) {
	c.raw.SetWriteDeadline(time.Now().Add(c.timeout))
	if err := c.conn.PrintfLine(format, args...); err != nil {
		return 0, "", err
	}
	return c.readMsg(expect)
}

var pasvRe = regexp.MustCompile(`(\d+),(\d+),(\d+),(\d+),(\d+),(\d+)`)

// pasv opens the passive data connection. The address the server announces
// is ignored in favour of the control connection's host: it is the same
// machine, and NAT or a second interface can make the announced one wrong.
func (c *ftpsClient) pasv() (net.Conn, error) {
	_, msg, err := c.cmd(227, "PASV")
	if err != nil {
		return nil, err
	}
	m := pasvRe.FindStringSubmatch(msg)
	if m == nil {
		return nil, fmt.Errorf("PASVの応答を解釈できません: %q", msg)
	}
	hi, _ := strconv.Atoi(m[5])
	lo, _ := strconv.Atoi(m[6])
	addr := net.JoinHostPort(c.host, strconv.Itoa(hi<<8|lo))
	return net.DialTimeout("tcp", addr, c.timeout)
}

// size returns the size of a remote file, or an error.
func (c *ftpsClient) size(name string) (int64, error) {
	_, msg, err := c.cmd(213, "SIZE %s", name)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(msg, 10, 64)
}

// stor uploads r (size bytes) to name. progress, if non-nil, is called with
// the number of bytes sent so far.
func (c *ftpsClient) stor(name string, r io.Reader, size int64, progress func(int64)) error {
	data, err := c.pasv()
	if err != nil {
		return fmt.Errorf("データ接続を開けません: %w", err)
	}
	defer data.Close()
	if _, _, err := c.cmd(100, "STOR %s", name); err != nil {
		return fmt.Errorf("STORが拒否されました(SDカードが入っているか確認してください): %w", err)
	}
	var w net.Conn = data
	if c.mode == dataTLS {
		tc := tls.Client(data, c.tlsConf)
		tc.SetDeadline(time.Now().Add(c.timeout))
		if err := tc.Handshake(); err != nil {
			return fmt.Errorf("データ接続のTLSハンドシェイクに失敗: %w", err)
		}
		w = tc
	}

	buf := make([]byte, 64*1024)
	var sent int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			w.SetWriteDeadline(time.Now().Add(c.timeout))
			if _, err := w.Write(buf[:n]); err != nil {
				return fmt.Errorf("送信中に接続が切れました(%d/%dバイト): %w", sent, size, err)
			}
			sent += int64(n)
			if progress != nil {
				progress(sent)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	// Closing ends the upload (TLS sends close_notify first).
	if err := w.Close(); err != nil && c.mode == dataTLS {
		return fmt.Errorf("データ接続を閉じられません: %w", err)
	}

	// Wait for "226 Transfer complete": only then is the file on the card, and
	// a print started earlier can fail with a card read error. Some firmwares
	// answer late, or answer an error although the file arrived intact, so on
	// anything but 226 the size on the printer decides.
	saved := c.timeout
	c.timeout = max(saved, 60*time.Second)
	_, _, err = c.readMsg(226)
	c.timeout = saved
	if err == nil {
		return nil
	}
	got, serr := c.size(name)
	if serr == nil && got == size {
		return nil
	}
	return fmt.Errorf("転送完了を確認できません(プリンタ上のサイズ %d / 期待値 %d): %w", got, size, err)
}

func (c *ftpsClient) Close() error {
	c.raw.SetDeadline(time.Now().Add(3 * time.Second))
	c.conn.PrintfLine("QUIT")
	c.conn.ReadResponse(0)
	return c.raw.Close()
}

// uploadOptions configures upload.
type uploadOptions struct {
	Host, Port, AccessCode string
	Modes                  []dataMode // tried in order
	Timeout                time.Duration
	Progress               func(sent, total int64)
	Logf                   func(format string, args ...any)
}

// upload sends the file at path to remoteName on the printer's SD card,
// trying each data mode in turn. It returns the mode that worked.
func upload(path, remoteName string, opt uploadOptions) (dataMode, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	size := st.Size()
	var errs []error
	for _, mode := range opt.Modes {
		err := func() error {
			c, err := dialFTPS(opt.Host, opt.Port, opt.AccessCode, mode, opt.Timeout)
			if err != nil {
				return err
			}
			defer c.Close()
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			var progress func(int64)
			if opt.Progress != nil {
				progress = func(n int64) { opt.Progress(n, size) }
			}
			return c.stor(remoteName, f, size, progress)
		}()
		if err == nil {
			return mode, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", mode, err))
		if !retryable(err) {
			break
		}
		if opt.Logf != nil && len(errs) < len(opt.Modes) {
			opt.Logf("%sでの送信に失敗しました。別の方式で再試行します: %v", mode, err)
		}
	}
	return 0, errors.Join(errs...)
}
