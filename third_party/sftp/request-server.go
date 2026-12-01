package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	rdebug "runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
)

const defaultMaxTxPacket uint32 = 1 << 15

// Handlers contains the 4 SFTP server request handlers.
type Handlers struct {
	FileGet  FileReader
	FilePut  FileWriter
	FileCmd  FileCmder
	FileList FileLister
}

// RequestServer abstracts the sftp protocol with an http request-like protocol
type RequestServer struct {
	Handlers Handlers

	*serverConn
	pktMgr *packetManager

	startDirectory string
	maxTxPacket    uint32
	maxHandles     int
	budget         *HandleBudget

	mu           sync.RWMutex
	handleCount  int
	openRequests map[string]*Request
}

// A RequestServerOption is a function which applies configuration to a RequestServer.
type RequestServerOption func(*RequestServer)

// WithRSAllocator enable the allocator.
// After processing a packet we keep in memory the allocated slices
// and we reuse them for new packets.
// The allocator is experimental
func WithRSAllocator() RequestServerOption {
	return func(rs *RequestServer) {
		alloc := newAllocator()
		rs.pktMgr.alloc = alloc
		rs.conn.alloc = alloc
	}
}

// WithStartDirectory sets a start directory to use as base for relative paths.
// If unset the default is "/"
func WithStartDirectory(startDirectory string) RequestServerOption {
	return func(rs *RequestServer) {
		rs.startDirectory = cleanPath(startDirectory)
	}
}

// WithRSMaxTxPacket sets the maximum size of the payload returned to the client,
// measured in bytes. The default value is 32768 bytes, and this option
// can only be used to increase it. Setting this option to a larger value
// should be safe, because the client decides the size of the requested payload.
//
// The default maximum packet size is 32768 bytes.
func WithRSMaxTxPacket(size uint32) RequestServerOption {
	return func(rs *RequestServer) {
		if size < defaultMaxTxPacket {
			return
		}

		rs.maxTxPacket = size
	}
}

// WithRSMaxHandles makes OPEN and OPENDIR fail once n handles are open.
// By default there is no limit, and each handle may hold a file descriptor and memory.
func WithRSMaxHandles(n int) RequestServerOption {
	return func(rs *RequestServer) {
		rs.maxHandles = n
	}
}

// HandleBudget bounds the handles open in all the RequestServers given it with
// WithRSHandleBudget: a process serving many clients keeps its file descriptors
// within one limit, where WithRSMaxHandles bounds each server on its own.
type HandleBudget struct {
	max int64
	n   atomic.Int64
}

// NewHandleBudget is a budget of max handles.
func NewHandleBudget(max int) *HandleBudget {
	return &HandleBudget{max: int64(max)}
}

// take reports false, taking nothing, when the budget is spent. The count never
// goes over max, even for a moment: a take while another one fails still succeeds.
func (b *HandleBudget) take() bool {
	if b == nil {
		return true
	}
	for {
		n := b.n.Load()
		if n >= b.max {
			return false
		}
		if b.n.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (b *HandleBudget) give() {
	if b != nil {
		b.n.Add(-1)
	}
}

// WithRSHandleBudget makes OPEN and OPENDIR fail once b's handles are all open,
// in this server and the others sharing b.
func WithRSHandleBudget(b *HandleBudget) RequestServerOption {
	return func(rs *RequestServer) {
		rs.budget = b
	}
}

// WithRSSequential processes requests one at a time, in the order they are received.
//
// By default, reads and writes run concurrently with each other and with the other
// requests, so a request can see or undo the effect of a write sent before it:
// two writes to the same range can land in either order, and a FSTAT or FSETSTAT
// sent after a WRITE can run before it. OpenSSH's sftp-server is sequential.
func WithRSSequential() RequestServerOption {
	return func(rs *RequestServer) {
		rs.pktMgr.sequential = true
	}
}

// NewRequestServer creates/allocates/returns new RequestServer.
// Normally there will be one server per user-session.
func NewRequestServer(rwc io.ReadWriteCloser, h Handlers, options ...RequestServerOption) *RequestServer {
	svrConn := &serverConn{
		conn: conn{
			Reader:      rwc,
			WriteCloser: rwc,
		},
	}
	rs := &RequestServer{
		Handlers: h,

		serverConn: svrConn,
		pktMgr:     newPktMgr(svrConn),

		startDirectory: "/",
		maxTxPacket:    defaultMaxTxPacket,

		openRequests: make(map[string]*Request),
	}

	for _, o := range options {
		o(rs)
	}
	return rs
}

// New Open packet/Request
func (rs *RequestServer) nextRequest(r *Request) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	rs.handleCount++

	r.handle = strconv.Itoa(rs.handleCount)
	rs.openRequests[r.handle] = r

	return r.handle
}

// handleLimitReached reports whether no more handle may be opened (see WithRSMaxHandles).
func (rs *RequestServer) handleLimitReached() bool {
	if rs.maxHandles <= 0 {
		return false
	}
	rs.mu.RLock()
	defer rs.mu.RUnlock()
	return len(rs.openRequests) >= rs.maxHandles
}

var errTooManyHandles = errors.New("too many open handles")

// Returns Request from openRequests, bool is false if it is missing.
//
// The Requests in openRequests work essentially as open file descriptors that
// you can do different things with. What you are doing with it are denoted by
// the first packet of that type (read/write/etc).
func (rs *RequestServer) getRequest(handle string) (*Request, bool) {
	rs.mu.RLock()
	defer rs.mu.RUnlock()

	r, ok := rs.openRequests[handle]
	return r, ok
}

// Close the Request and clear from openRequests map
func (rs *RequestServer) closeRequest(handle string) error {
	rs.mu.Lock()
	defer rs.mu.Unlock()

	if r, ok := rs.openRequests[handle]; ok {
		delete(rs.openRequests, handle)
		rs.budget.give()
		return r.close()
	}

	return EBADF
}

// Close the read/write/closer to trigger exiting the main server loop
func (rs *RequestServer) Close() error { return rs.conn.Close() }

func (rs *RequestServer) serveLoop(pktChan chan<- orderedRequest) error {
	defer close(pktChan) // shuts down sftpServerWorkers

	var err error
	var pkt requestPacket
	var pktType fxp
	var pktBytes []byte

	for {
		pktType, pktBytes, err = rs.serverConn.recvPacket(rs.pktMgr.getNextOrderID())
		if err != nil {
			// we don't care about releasing allocated pages here, the server will quit and the allocator freed
			return err
		}

		pkt, err = makePacket(rxPacket{pktType, pktBytes})
		if err != nil {
			switch {
			case errors.Is(err, errUnknownExtendedPacket):
				// do nothing
			default:
				debug("makePacket err: %v", err)
				rs.conn.Close() // shuts down recvPacket
				return err
			}
		}

		pktChan <- rs.pktMgr.newOrderedRequest(pkt)
	}
}

// Serve requests for user session
func (rs *RequestServer) Serve() error {
	defer func() {
		if rs.pktMgr.alloc != nil {
			rs.pktMgr.alloc.Free()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	runWorker := func(ch chan orderedRequest) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := rs.packetWorker(ctx, ch); err != nil {
				rs.conn.Close() // shuts down recvPacket
			}
		}()
	}
	pktChan := rs.pktMgr.workerChan(runWorker)

	err := rs.serveLoop(pktChan)

	wg.Wait() // wait for all workers to exit

	rs.mu.Lock()
	defer rs.mu.Unlock()

	// make sure all open requests are properly closed
	// (eg. possible on dropped connections, client crashes, etc.)
	for handle, req := range rs.openRequests {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		req.transferError(err)

		delete(rs.openRequests, handle)
		rs.budget.give()
		req.close()
	}

	return err
}

func (rs *RequestServer) packetWorker(ctx context.Context, pktChan chan orderedRequest) error {
	for pkt := range pktChan {
		orderID := pkt.orderID()
		if epkt, ok := pkt.requestPacket.(*sshFxpExtendedPacket); ok {
			if epkt.SpecificPacket != nil {
				pkt.requestPacket = epkt.SpecificPacket
			}
		}

		rpkt := rs.handlePacket(ctx, pkt.requestPacket, orderID)

		rs.pktMgr.readyPacket(
			rs.pktMgr.newOrderedResponse(rpkt, orderID))
	}
	return nil
}

// handlePacket answers one packet. A panic in a handler fails that request, instead of
// the whole process, which may serve other connections or, as in Lima, run the VM.
func (rs *RequestServer) handlePacket(ctx context.Context, pkt requestPacket, orderID uint32) (rpkt responsePacket) {
	defer func() {
		if p := recover(); p != nil {
			debug("handlePacket: panic: %v\n%s", p, rdebug.Stack())
			rpkt = statusFromError(pkt.id(), fmt.Errorf("sftp server: internal error: %v", p))
		}
	}()

	switch pkt := pkt.(type) {
	case *sshFxInitPacket:
		rpkt = &sshFxVersionPacket{Version: sftpProtocolVersion, Extensions: sftpExtensions}
	case *sshFxpClosePacket:
		handle := pkt.getHandle()
		rpkt = statusFromError(pkt.ID, rs.closeRequest(handle))
	case *sshFxpRealpathPacket:
		var realPath string
		var err error

		switch pather := rs.Handlers.FileList.(type) {
		case RealPathFileLister:
			realPath, err = pather.RealPath(pkt.getPath())
		case legacyRealPathFileLister:
			realPath = pather.RealPath(pkt.getPath())
		default:
			realPath = cleanPathWithBase(rs.startDirectory, pkt.getPath())
		}
		if err != nil {
			rpkt = statusFromError(pkt.ID, err)
		} else {
			rpkt = cleanPacketPath(pkt, realPath)
		}
	case *sshFxpFsyncPacket:
		request, ok := rs.getRequest(pkt.Handle)
		if !ok {
			rpkt = statusFromError(pkt.ID, EBADF)
		} else if s, ok := request.opened().(interface{ Sync() error }); ok {
			rpkt = statusFromError(pkt.ID, s.Sync())
		} else {
			rpkt = statusFromError(pkt.ID, ErrSSHFxOpUnsupported)
		}
	case *sshFxpOpendirPacket:
		// Every handle in openRequests took one from the budget: closeRequest gives it back.
		if rs.handleLimitReached() || !rs.budget.take() {
			rpkt = statusFromError(pkt.ID, errTooManyHandles)
			break
		}
		request := requestFromPacket(ctx, pkt, rs.startDirectory)
		handle := rs.nextRequest(request)
		// An error, or a panic in the handler: the handle goes, its budget back.
		opened := false
		defer func() {
			if !opened {
				rs.closeRequest(handle)
			}
		}()
		rpkt = request.opendir(rs.Handlers, pkt)
		_, opened = rpkt.(*sshFxpHandlePacket)
	case *sshFxpOpenPacket:
		if rs.handleLimitReached() || !rs.budget.take() {
			rpkt = statusFromError(pkt.ID, errTooManyHandles)
			break
		}
		request := requestFromPacket(ctx, pkt, rs.startDirectory)
		handle := rs.nextRequest(request)
		opened := false
		defer func() {
			if !opened {
				rs.closeRequest(handle)
			}
		}()
		rpkt = request.open(rs.Handlers, pkt)
		_, opened = rpkt.(*sshFxpHandlePacket)
	case *sshFxpFstatPacket:
		handle := pkt.getHandle()
		request, ok := rs.getRequest(handle)
		if !ok {
			rpkt = statusFromError(pkt.ID, EBADF)
		} else {
			request = &Request{
				Method:     "Stat",
				Filepath:   cleanPathWithBase(rs.startDirectory, request.Filepath),
				handleFile: request.opened(),
			}
			rpkt = request.call(rs.Handlers, pkt, rs.pktMgr.alloc, orderID, rs.maxTxPacket)
		}
	case *sshFxpFsetstatPacket:
		handle := pkt.getHandle()
		request, ok := rs.getRequest(handle)
		if !ok {
			rpkt = statusFromError(pkt.ID, EBADF)
		} else {
			request = &Request{
				Method:     "Setstat",
				Filepath:   cleanPathWithBase(rs.startDirectory, request.Filepath),
				handleFile: request.opened(),
			}
			rpkt = request.call(rs.Handlers, pkt, rs.pktMgr.alloc, orderID, rs.maxTxPacket)
		}
	case *sshFxpExtendedPacketPosixRename:
		request := &Request{
			Method:   "PosixRename",
			Filepath: cleanPathWithBase(rs.startDirectory, pkt.Oldpath),
			Target:   cleanPathWithBase(rs.startDirectory, pkt.Newpath),
		}
		rpkt = request.call(rs.Handlers, pkt, rs.pktMgr.alloc, orderID, rs.maxTxPacket)
	case *sshFxpExtendedPacketStatVFS:
		request := &Request{
			Method:   "StatVFS",
			Filepath: cleanPathWithBase(rs.startDirectory, pkt.Path),
		}
		rpkt = request.call(rs.Handlers, pkt, rs.pktMgr.alloc, orderID, rs.maxTxPacket)
	case hasHandle:
		handle := pkt.getHandle()
		request, ok := rs.getRequest(handle)
		if !ok {
			rpkt = statusFromError(pkt.id(), EBADF)
		} else {
			rpkt = request.call(rs.Handlers, pkt, rs.pktMgr.alloc, orderID, rs.maxTxPacket)
		}
	case hasPath:
		request := requestFromPacket(ctx, pkt, rs.startDirectory)
		rpkt = request.call(rs.Handlers, pkt, rs.pktMgr.alloc, orderID, rs.maxTxPacket)
		request.close()
	default:
		rpkt = statusFromError(pkt.id(), ErrSSHFxOpUnsupported)
	}
	return rpkt
}

// clean and return name packet for file
func cleanPacketPath(pkt *sshFxpRealpathPacket, realPath string) responsePacket {
	return &sshFxpNamePacket{
		ID: pkt.id(),
		NameAttrs: []*sshFxpNameAttr{
			{
				Name:     realPath,
				LongName: realPath,
				Attrs:    emptyFileStat,
			},
		},
	}
}

// Makes sure we have a clean POSIX (/) absolute path to work with
func cleanPath(p string) string {
	return cleanPathWithBase("/", p)
}

func cleanPathWithBase(base, p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	if !path.IsAbs(p) {
		return path.Join(base, p)
	}
	return p
}
