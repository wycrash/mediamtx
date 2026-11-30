package hls

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/bluenviron/mediamtx/internal/auth"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/externalcmd"
	"github.com/bluenviron/mediamtx/internal/hooks"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/unit"
)

const (
	// Keep sessions long enough for VLC / slow players that refresh media
	// playlists infrequently; expired sessions caused HTTP 401 mid-playback.
	sessionCloseAfterInactivity  = 5 * time.Minute
	sessionInactivityCheckPeriod = sessionCloseAfterInactivity / 3
)

type sessionServer interface {
	logger.Writer
	getOrCreateMuxer(string, *session, bool) (*muxer, error)
	closeSession(*session)
}

type session struct {
	wg              *sync.WaitGroup
	remoteAddr      string
	pathName        string
	query           string
	userAgent       string
	credentials     *auth.Credentials
	isCDN           bool
	externalCmdPool *externalcmd.Pool
	pathManager     serverPathManager
	server          sessionServer

	ctx              context.Context
	ctxCancel        func()
	ip               string
	uuid             uuid.UUID
	secret           uuid.UUID
	created          time.Time
	userMutex        sync.RWMutex
	user             string
	expiresAt        *time.Time
	lastRequestTime  atomic.Int64
	bytesSent        atomic.Uint64
	sourceOnDemand   bool
	muxerInstanceMux sync.RWMutex
	muxerInstance    *muxerInstance
	innerErr         error

	chReady chan struct{}
}

func (s *session) initialize() {
	s.ctx, s.ctxCancel = context.WithCancel(context.Background())
	s.ip, _, _ = net.SplitHostPort(s.remoteAddr)
	s.uuid = uuid.New()
	s.secret = uuid.New()
	s.created = time.Now()
	s.lastRequestTime.Store(time.Now().UnixNano())
	s.chReady = make(chan struct{})

	if s.isCDN {
		s.Log(logger.Info, "created (CDN)")
	} else {
		s.Log(logger.Info, "created by %s", s.remoteAddr)
	}

	s.wg.Add(1)
	go s.run()
}

// called by path or path manager.
// not implemented since closing the Muxer instance is enough to close every associated session.
func (s *session) Close() {
}

func (s *session) close2() {
	s.ctxCancel()
}

// Log implements logger.Writer.
func (s *session) Log(level logger.Level, format string, args ...any) {
	id := hex.EncodeToString(s.uuid[:4])
	s.server.Log(level, "[session %v] "+format, append([]any{id}, args...)...)
}

func (s *session) run() {
	defer s.wg.Done()

	err := s.runInner()

	select {
	case <-s.chReady:
	default:
		s.innerErr = err
		close(s.chReady)
	}

	s.ctxCancel()

	s.server.closeSession(s)

	s.Log(logger.Info, "closed: %v", err)
}

func (s *session) runInner() error {
	errGroup, errGroupCtx := errgroup.WithContext(context.Background())

	errGroup.Go(func() error {
		select {
		case <-s.ctx.Done():
			return fmt.Errorf("terminated")
		case <-errGroupCtx.Done():
			return fmt.Errorf("terminated")
		}
	})

	errGroup.Go(func() error {
		return s.runInner2(errGroupCtx, errGroup)
	})

	return errGroup.Wait()
}

func (s *session) runInner2(errGroupCtx context.Context, errGroup *errgroup.Group) error {
	accessReq := defs.PathAccessRequest{
		Name:                 s.pathName,
		Publish:              false,
		Proto:                auth.ProtocolHLS,
		ID:                   &s.uuid,
		EnableAskCredentials: true,
	}

	if s.isCDN {
		accessReq.SkipAuth = true
	} else {
		accessReq.Query = s.query
		accessReq.UserAgent = s.userAgent
		accessReq.Credentials = s.credentials
		accessReq.IP = net.ParseIP(s.ip)
	}

	res, err := s.pathManager.AddReader(defs.PathAddReaderReq{
		Author:        s,
		AccessRequest: accessReq,
	})
	if err != nil {
		return err
	}

	defer res.Path.RemoveReader(defs.PathRemoveReaderReq{Author: s})

	if res.AuthRes.ExpiresAt != nil {
		errGroup.Go(func() error {
			select {
			case <-time.After(time.Until(*res.AuthRes.ExpiresAt)):
				return errors.New("session expired")
			case <-errGroupCtx.Done():
				return fmt.Errorf("terminated")
			}
		})
	}

	s.userMutex.Lock()
	s.user = res.AuthRes.User
	s.expiresAt = res.AuthRes.ExpiresAt
	s.userMutex.Unlock()

	s.sourceOnDemand = res.Path.SafeConf().SourceOnDemand

	muxerInstance, err := s.getMuxerInstance()
	if err != nil {
		return err
	}

	reader := &stream.Reader{
		Parent: s,
	}

	// this is needed to increase stream outbound bytes for every HLS session,
	// even if HLS sessions are not directly attached to streams (they are through muxers).
	for _, medi := range res.Stream.OrigDesc.Medias {
		for _, forma := range medi.Formats {
			if slices.Contains(muxerInstance.reader.Formats(), forma) {
				reader.OnData(medi, forma, func(_ *unit.Unit) error {
					return nil
				})
			}
		}
	}

	res.Stream.AddReader(reader)
	defer res.Stream.RemoveReader(reader)

	s.Log(logger.Info, "is reading from muxer '%s'", s.pathName)

	onUnreadHook := hooks.OnRead(hooks.OnReadParams{
		Logger:          s,
		ExternalCmdPool: s.externalCmdPool,
		Conf:            res.Path.SafeConf(),
		ExternalCmdEnv:  res.Path.ExternalCmdEnv(),
		Reader:          *s.APIReaderDescribe(),
		Query:           s.query,
	})
	defer onUnreadHook()

	close(s.chReady)

	activityCheckTimer := time.NewTimer(sessionInactivityCheckPeriod)
	defer func() {
		activityCheckTimer.Stop()
	}()

	var muxerInstanceDone <-chan struct{}
	if s.isCDN {
		muxerInstanceDone = muxerInstance.ctx.Done()
	}

	for {
		select {
		case <-errGroupCtx.Done():
			return fmt.Errorf("terminated")

		case <-activityCheckTimer.C:
			if time.Since(time.Unix(0, s.lastRequestTime.Load())) > sessionCloseAfterInactivity {
				return fmt.Errorf("inactive")
			}
			activityCheckTimer = time.NewTimer(sessionInactivityCheckPeriod)

		case <-muxerInstanceDone:
			return fmt.Errorf("muxer instance closed")
		}
	}
}

func (s *session) getMuxerInstance() (*muxerInstance, error) {
	s.muxerInstanceMux.RLock()
	instance := s.muxerInstance
	s.muxerInstanceMux.RUnlock()

	if instance != nil && instance.ctx.Err() == nil {
		return instance, nil
	}

	muxer, err := s.server.getOrCreateMuxer(s.pathName, s, s.sourceOnDemand)
	if err != nil {
		return nil, err
	}

	instance = muxer.getInstance()
	if instance == nil {
		return nil, fmt.Errorf("muxer instance not available")
	}

	s.muxerInstanceMux.Lock()
	s.muxerInstance = instance
	s.muxerInstanceMux.Unlock()

	return instance, nil
}

func (s *session) handleRequest(ctx *gin.Context, q url.Values) error {
	s.lastRequestTime.Store(time.Now().UnixNano())

	ctx.Writer = &responseWriterCounter{
		ResponseWriter: ctx.Writer,
		bytesSent:      &s.bytesSent,
	}

	select {
	case <-s.chReady:
	case <-s.ctx.Done():
		select {
		case <-s.chReady:
		default:
			return fmt.Errorf("terminated")
		}
	}

	if s.innerErr != nil {
		return s.innerErr
	}

	if !s.isCDN {
		if cookie, err2 := ctx.Request.Cookie("cookieCheck"); err2 == nil && cookie.Value == "1" {
			// Use exclusively partitioned cookies for safety reasons.
			// Unfortunately they are available on HTTPS only. In case of HTTP, fall back to query parameters,
			// which are still not shared between different pages/domains but are visible in the URL.
			http.SetCookie(ctx.Writer, &http.Cookie{
				Name:        sessionCookieName,
				Value:       s.secret.String(),
				SameSite:    http.SameSiteNoneMode,
				Secure:      true,
				Partitioned: true,
				HttpOnly:    true,
			})
		} else {
			q.Set(sessionQueryParamName, s.secret.String())
			ctx.Request.URL.RawQuery = q.Encode()
		}
	}

	muxerInstance, err := s.getMuxerInstance()
	if err != nil {
		return err
	}

	muxerInstance.handleRequest(ctx, s.isCDN)
	return nil
}

func (s *session) apiItem() *defs.APIHLSSession {
	s.userMutex.RLock()
	user := s.user
	expiresAt := s.expiresAt
	s.userMutex.RUnlock()

	outboundBytes := s.bytesSent.Load()

	return &defs.APIHLSSession{
		ID:            s.uuid,
		Created:       s.created,
		RemoteAddr:    s.remoteAddr,
		Path:          s.pathName,
		Query:         s.query,
		User:          user,
		ExpiresAt:     expiresAt,
		UserAgent:     s.userAgent,
		IsCDN:         s.isCDN,
		OutboundBytes: outboundBytes,
	}
}

func (s *session) APIReaderDescribe() *defs.APIPathReader {
	return &defs.APIPathReader{
		Type: defs.APIPathReaderTypeHLSSession,
		ID:   s.uuid.String(),
	}
}
