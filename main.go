package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bluenviron/gortsplib/v4"
	"github.com/bluenviron/gortsplib/v4/pkg/base"
	"github.com/bluenviron/gortsplib/v4/pkg/description"
	"github.com/bluenviron/gortsplib/v4/pkg/format"
	"github.com/pion/webrtc/v4"
)

const (
	audioPayloadType = 111
	videoPayloadType = 102
)

type config struct {
	clientID     string
	clientSecret string
	projectID    string
	refreshToken string
	deviceID     string
	rtspAddress  string
	icePortMin   uint16
	icePortMax   uint16
}

func loadConfig() (config, error) {
	var cfg config
	var err error

	required := []struct {
		name string
		dest *string
	}{
		{"CLIENT_ID", &cfg.clientID},
		{"CLIENT_SECRET", &cfg.clientSecret},
		{"PROJECT_ID", &cfg.projectID},
		{"REFRESH_TOKEN", &cfg.refreshToken},
		{"DEVICE_ID", &cfg.deviceID},
	}
	for _, field := range required {
		value := strings.TrimSpace(os.Getenv(field.name))
		if value == "" {
			return config{}, fmt.Errorf("required environment variable %s is not set", field.name)
		}
		*field.dest = value
	}

	cfg.rtspAddress = envOrDefault("RTSP_ADDRESS", ":8554")
	cfg.icePortMin, err = envPort("ICE_PORT_MIN", 50000)
	if err != nil {
		return config{}, err
	}
	cfg.icePortMax, err = envPort("ICE_PORT_MAX", 50100)
	if err != nil {
		return config{}, err
	}
	if cfg.icePortMin > cfg.icePortMax {
		return config{}, errors.New("ICE_PORT_MIN must be less than or equal to ICE_PORT_MAX")
	}
	return cfg, nil
}

func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envPort(name string, fallback uint16) (uint16, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseUint(value, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%s must be a valid UDP port between 1 and 65535", name)
	}
	return uint16(n), nil
}

type oauthToken struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

type googleClient struct {
	cfg        config
	httpClient *http.Client

	mu             sync.Mutex
	accessToken    string
	accessTokenExp time.Time
}

func newGoogleClient(cfg config) *googleClient {
	return &googleClient{
		cfg:        cfg,
		httpClient: &http.Client{Timeout: 20 * time.Second},
	}
}

func (g *googleClient) token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.accessToken != "" && time.Until(g.accessTokenExp) > time.Minute {
		return g.accessToken, nil
	}

	form := url.Values{
		"client_id":     {g.cfg.clientID},
		"client_secret": {g.cfg.clientSecret},
		"refresh_token": {g.cfg.refreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("create OAuth token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("refresh OAuth access token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", responseError("refresh OAuth access token", resp)
	}

	var token oauthToken
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&token); err != nil {
		return "", fmt.Errorf("decode OAuth token response: %w", err)
	}
	if token.AccessToken == "" || token.ExpiresIn <= 0 {
		return "", errors.New("OAuth token response did not contain a valid access token")
	}
	g.accessToken = token.AccessToken
	g.accessTokenExp = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second)
	return g.accessToken, nil
}

func (g *googleClient) invalidateToken(token string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.accessToken == token {
		g.accessTokenExp = time.Time{}
	}
}

func responseError(action string, resp *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return fmt.Errorf("%s: HTTP %s (read response body: %w)", action, resp.Status, err)
	}
	detail := strings.TrimSpace(string(body))
	if detail == "" {
		return fmt.Errorf("%s: HTTP %s", action, resp.Status)
	}
	return fmt.Errorf("%s: HTTP %s: %s", action, resp.Status, detail)
}

func (g *googleClient) executeCommand(ctx context.Context, command string, params any, result any) error {
	body, err := json.Marshal(struct {
		Command string `json:"command"`
		Params  any    `json:"params"`
	}{Command: command, Params: params})
	if err != nil {
		return fmt.Errorf("encode SDM command: %w", err)
	}

	endpoint := fmt.Sprintf(
		"https://smartdevicemanagement.googleapis.com/v1/enterprises/%s/devices/%s:executeCommand",
		url.PathEscape(g.cfg.projectID),
		url.PathEscape(g.cfg.deviceID),
	)
	for attempt := 0; attempt < 2; attempt++ {
		token, err := g.token(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("create SDM command request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := g.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("execute SDM command %s: %w", command, err)
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			g.invalidateToken(token)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err := responseError("execute SDM command "+command, resp)
			resp.Body.Close()
			return err
		}

		var response struct {
			Results json.RawMessage `json:"results"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("decode SDM command %s response: %w", command, err)
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(response.Results, result); err != nil {
			return fmt.Errorf("decode SDM command %s results: %w", command, err)
		}
		return nil
	}
	return errors.New("SDM request was unauthorized after refreshing the access token")
}

type streamResult struct {
	AnswerSDP     string `json:"answerSdp"`
	MediaSession  string `json:"mediaSessionId"`
	ExpiresAtText string `json:"expiresAt"`
}

func (r streamResult) expiry() (time.Time, error) {
	expiry, err := time.Parse(time.RFC3339, r.ExpiresAtText)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid stream expiry %q: %w", r.ExpiresAtText, err)
	}
	return expiry, nil
}

type rtspPublisher struct {
	streamMutex sync.RWMutex
	stream      *gortsplib.ServerStream
	audioMedia  *description.Media
	videoMedia  *description.Media
}

func (p *rtspPublisher) OnConnOpen(*gortsplib.ServerHandlerOnConnOpenCtx)         {}
func (p *rtspPublisher) OnConnClose(*gortsplib.ServerHandlerOnConnCloseCtx)       {}
func (p *rtspPublisher) OnSessionOpen(*gortsplib.ServerHandlerOnSessionOpenCtx)   {}
func (p *rtspPublisher) OnSessionClose(*gortsplib.ServerHandlerOnSessionCloseCtx) {}

func (p *rtspPublisher) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	stream := p.getStream()
	if stream == nil {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, stream, nil
}

func (p *rtspPublisher) OnAnnounce(*gortsplib.ServerHandlerOnAnnounceCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusMethodNotAllowed}, nil
}

func (p *rtspPublisher) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	stream := p.getStream()
	if stream == nil {
		return &base.Response{StatusCode: base.StatusServiceUnavailable}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, stream, nil
}

func (p *rtspPublisher) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (p *rtspPublisher) OnRecord(*gortsplib.ServerHandlerOnRecordCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusMethodNotAllowed}, nil
}

func (p *rtspPublisher) getStream() *gortsplib.ServerStream {
	p.streamMutex.RLock()
	defer p.streamMutex.RUnlock()
	return p.stream
}

func (p *rtspPublisher) setStream(stream *gortsplib.ServerStream) {
	p.streamMutex.Lock()
	defer p.streamMutex.Unlock()
	p.stream = stream
}

func startRTSP(address string) (*rtspPublisher, *gortsplib.Server, error) {
	h264Formats := make([]format.Format, 0, len(h264Profiles))
	for _, profile := range h264Profiles {
		h264Format := &format.Generic{
			PayloadTyp: profile.payloadType,
			RTPMa:      "H264/90000",
			FMT: map[string]string{
				"level-asymmetry-allowed": "1",
				"packetization-mode":      "1",
				"profile-level-id":        profile.profile,
			},
		}
		if err := h264Format.Init(); err != nil {
			return nil, nil, fmt.Errorf("initialize H264 RTSP format %s: %w", profile.profile, err)
		}
		h264Formats = append(h264Formats, h264Format)
	}
	audioMedia := &description.Media{
		Type:    description.MediaTypeAudio,
		Control: "0",
		Formats: []format.Format{&format.Opus{PayloadTyp: audioPayloadType, ChannelCount: 2}},
	}
	videoMedia := &description.Media{
		Type:    description.MediaTypeVideo,
		Control: "1",
		Formats: h264Formats,
	}
	publisher := &rtspPublisher{
		audioMedia: audioMedia,
		videoMedia: videoMedia,
	}
	server := &gortsplib.Server{
		Handler:     publisher,
		RTSPAddress: address,
	}
	if err := server.Start(); err != nil {
		return nil, nil, fmt.Errorf("start RTSP server: %w", err)
	}

	stream := &gortsplib.ServerStream{
		Server: server,
		Desc: &description.Session{
			Title:  "Nest camera",
			Medias: []*description.Media{audioMedia, videoMedia},
		},
	}
	if err := stream.Initialize(); err != nil {
		server.Close()
		return nil, nil, fmt.Errorf("initialize RTSP stream: %w", err)
	}
	publisher.setStream(stream)
	return publisher, server, nil
}

func (p *rtspPublisher) acceptTrack(track *webrtc.TrackRemote, videoPacket chan<- struct{}, trackError chan<- error) {
	var media *description.Media
	switch {
	case strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeOpus) &&
		track.Codec().PayloadType == audioPayloadType:
		media = p.audioMedia
	case strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeH264) &&
		isH264PayloadType(uint8(track.Codec().PayloadType)):
		media = p.videoMedia
	default:
		select {
		case trackError <- fmt.Errorf("unsupported camera track codec %s (payload type %d)", track.Codec().MimeType, track.Codec().PayloadType):
		default:
		}
		return
	}

	stream := p.getStream()
	if stream == nil {
		select {
		case trackError <- errors.New("RTSP stream is not initialized"):
		default:
		}
		return
	}

	go func() {
		firstPacket := true
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				select {
				case trackError <- fmt.Errorf("read %s RTP track: %w", track.Codec().MimeType, err):
				default:
				}
				return
			}
			if firstPacket {
				log.Printf("receiving camera %s RTP packets (payload type %d)", track.Codec().MimeType, packet.PayloadType)
				firstPacket = false
			}
			if err := stream.WritePacketRTP(media, packet); err != nil {
				select {
				case trackError <- fmt.Errorf("write %s packet to RTSP stream: %w", track.Codec().MimeType, err):
				default:
				}
				return
			}
			if media == p.videoMedia {
				select {
				case videoPacket <- struct{}{}:
				default:
				}
			}
		}
	}()
}

func isH264PayloadType(payloadType uint8) bool {
	for _, profile := range h264Profiles {
		if profile.payloadType == payloadType {
			return true
		}
	}
	return false
}

// Keep one H264 format so the camera's RTP payload type matches RTSP's SDP.
var h264Profiles = []struct {
	payloadType uint8
	profile     string
}{
	{102, "42001f"},
}

func newWebRTCAPI(cfg config) (*webrtc.API, error) {
	mediaEngine := &webrtc.MediaEngine{}
	if err := mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: audioPayloadType,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, fmt.Errorf("register Opus codec: %w", err)
	}
	for _, profile := range h264Profiles {
		if err := mediaEngine.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
				SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile.profile,
			},
			PayloadType: webrtc.PayloadType(profile.payloadType),
		}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, fmt.Errorf("register H264 codec profile %s: %w", profile.profile, err)
		}
	}

	settingEngine := webrtc.SettingEngine{}
	if err := settingEngine.SetEphemeralUDPPortRange(cfg.icePortMin, cfg.icePortMax); err != nil {
		return nil, fmt.Errorf("configure ICE UDP port range: %w", err)
	}
	return webrtc.NewAPI(
		webrtc.WithMediaEngine(mediaEngine),
		webrtc.WithSettingEngine(settingEngine),
	), nil
}

func connectCamera(ctx context.Context, api *webrtc.API, google *googleClient, publisher *rtspPublisher) error {
	pc, err := api.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}},
	})
	if err != nil {
		return fmt.Errorf("create WebRTC peer connection: %w", err)
	}

	var sessionID string
	defer func() {
		if sessionID != "" {
			stopCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := google.executeCommand(stopCtx, "sdm.devices.commands.CameraLiveStream.StopWebRtcStream",
				map[string]string{"mediaSessionId": sessionID}, nil); err != nil {
				log.Printf("stop camera WebRTC session: %v", err)
			}
		}
		if err := pc.Close(); err != nil {
			log.Printf("close WebRTC peer connection: %v", err)
		}
	}()

	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		return fmt.Errorf("add audio transceiver: %w", err)
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		return fmt.Errorf("add video transceiver: %w", err)
	}
	if _, err := pc.CreateDataChannel("data", nil); err != nil {
		return fmt.Errorf("create WebRTC data channel: %w", err)
	}

	connectionStates := make(chan webrtc.PeerConnectionState, 8)
	videoPackets := make(chan struct{}, 1)
	trackErrors := make(chan error, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("WebRTC peer connection state: %s", state)
		select {
		case connectionStates <- state:
		default:
		}
	})
	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		log.Printf("WebRTC ICE connection state: %s", state)
	})
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		log.Printf("camera WebRTC track negotiated: %s (payload type %d)", track.Codec().MimeType, track.Codec().PayloadType)
		publisher.acceptTrack(track, videoPackets, trackErrors)
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("create WebRTC offer: %w", err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("set WebRTC local offer: %w", err)
	}
	select {
	case <-gathered:
	case <-time.After(30 * time.Second):
		return errors.New("timed out gathering WebRTC ICE candidates")
	case <-ctx.Done():
		return ctx.Err()
	}

	var generated streamResult
	err = google.executeCommand(ctx, "sdm.devices.commands.CameraLiveStream.GenerateWebRtcStream",
		map[string]string{"offerSdp": pc.LocalDescription().SDP}, &generated)
	if err != nil {
		return fmt.Errorf("generate camera WebRTC stream: %w", err)
	}
	sessionID = generated.MediaSession
	if sessionID == "" || generated.AnswerSDP == "" {
		return errors.New("SDM response did not include a media session ID and answer SDP")
	}
	expiresAt, err := generated.expiry()
	if err != nil {
		return err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  generated.AnswerSDP,
	}); err != nil {
		return fmt.Errorf("set WebRTC remote answer: %w", err)
	}
	log.Printf("camera WebRTC stream established; session expires at %s", expiresAt.Format(time.RFC3339))

	extendAt := time.Until(expiresAt) - time.Minute
	if extendAt < time.Second {
		extendAt = time.Second
	}
	extendTimer := time.NewTimer(extendAt)
	defer extendTimer.Stop()
	connectionTimer := time.NewTimer(50 * time.Second)
	defer connectionTimer.Stop()
	videoTimer := time.NewTimer(50 * time.Second)
	defer videoTimer.Stop()

	var disconnectedTimer *time.Timer
	var disconnected <-chan time.Time
	connected := false
	for {
		select {
		case state := <-connectionStates:
			switch state {
			case webrtc.PeerConnectionStateConnected:
				connected = true
				connectionTimer.Stop()
				if disconnectedTimer != nil {
					disconnectedTimer.Stop()
					disconnectedTimer = nil
					disconnected = nil
				}
			case webrtc.PeerConnectionStateDisconnected:
				if disconnectedTimer == nil {
					disconnectedTimer = time.NewTimer(30 * time.Second)
					disconnected = disconnectedTimer.C
				}
			case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
				return fmt.Errorf("WebRTC connection entered state %s", state)
			}
		case <-disconnected:
			return errors.New("WebRTC connection remained disconnected for 30 seconds")
		case <-connectionTimer.C:
			if !connected {
				return errors.New("WebRTC connection did not establish within 50 seconds")
			}
		case <-videoTimer.C:
			return errors.New("camera sent no video RTP packets within 50 seconds")
		case <-videoPackets:
			if !connected {
				continue
			}
			if !videoTimer.Stop() {
				select {
				case <-videoTimer.C:
				default:
				}
			}
			videoTimer.Reset(30 * time.Second)
		case err := <-trackErrors:
			return err
		case <-extendTimer.C:
			var extended struct {
				ExpiresAt string `json:"expiresAt"`
			}
			err := google.executeCommand(ctx, "sdm.devices.commands.CameraLiveStream.ExtendWebRtcStream",
				map[string]string{"mediaSessionId": sessionID}, &extended)
			if err != nil {
				log.Printf("extend camera stream; reconnecting before expiry: %v", err)
				return fmt.Errorf("extend camera WebRTC session: %w", err)
			}
			nextExpiry, err := time.Parse(time.RFC3339, extended.ExpiresAt)
			if err != nil {
				return fmt.Errorf("parse extended stream expiry: %w", err)
			}
			log.Printf("camera WebRTC session extended until %s", nextExpiry.Format(time.RFC3339))
			nextExtend := time.Until(nextExpiry) - time.Minute
			if nextExtend < time.Second {
				nextExtend = time.Second
			}
			extendTimer.Reset(nextExtend)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func run(ctx context.Context, cfg config) error {
	publisher, rtspServer, err := startRTSP(cfg.rtspAddress)
	if err != nil {
		return err
	}
	defer func() {
		if stream := publisher.getStream(); stream != nil {
			stream.Close()
		}
		rtspServer.Close()
	}()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	serverErrors := make(chan error, 1)
	go func() {
		serverErrors <- rtspServer.Wait()
		cancel()
	}()

	api, err := newWebRTCAPI(cfg)
	if err != nil {
		return err
	}
	google := newGoogleClient(cfg)
	log.Printf("RTSP stream is ready at rtsp://<host>:8554/camera (no authentication)")

	delay := time.Second
	for runCtx.Err() == nil {
		started := time.Now()
		err := connectCamera(runCtx, api, google, publisher)
		if ctx.Err() != nil {
			break
		}
		if runCtx.Err() != nil {
			select {
			case serverErr := <-serverErrors:
				if serverErr != nil {
					return fmt.Errorf("RTSP server stopped: %w", serverErr)
				}
				return errors.New("RTSP server stopped unexpectedly")
			default:
				return errors.New("RTSP server stopped unexpectedly")
			}
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		log.Printf("camera stream interrupted: %v; retrying in %s", err, delay)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		if delay < time.Minute {
			delay *= 2
			if delay > time.Minute {
				delay = time.Minute
			}
		}
	}
	return nil
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}

var _ gortsplib.ServerHandler = (*rtspPublisher)(nil)
