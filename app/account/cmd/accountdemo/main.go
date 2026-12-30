package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/http/biz"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	"github.com/go-pantheon/lares/app/account/internal/server"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	gatev1 "github.com/go-pantheon/lares/gen/api/server/gate/intra/v1"
	"github.com/go-pantheon/lares/internal/startup"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	demoGameID     = int64(17)
	demoZone       = uint8(1)
	demoColor      = "blue"
	demoUsername   = "siduser73"
	demoPassword   = "sidpassword73"
	aesKeyLen      = 32
	multiSIDFirst  = ifacev1.ServerID(1)
	multiSIDSecond = ifacev1.ServerID(7)
)

type sidOutput struct {
	UID           int64  `json:"uid"`
	Color         string `json:"color"`
	SID           int64  `json:"sid"`
	LoginToken    string `json:"login_token"`
	ReissuedToken string `json:"reissued_token"`
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type sharedDemoEnv struct {
	uid    int64
	repo   *memoryRepo
	uc     *biz.AccountUseCase
	logs   *syncBuffer
	logger *slog.Logger
}

type demoHarness struct {
	sid        int64
	uid        int64
	repo       *memoryRepo
	logs       *syncBuffer
	hs         *khttp.Server
	baseURL    string
	httpClient *http.Client
	done       chan error
	closed     bool
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "lares-account failed")
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("invalid arguments")
	}

	switch args[0] {
	case "--sid":
		return runSID(ctx, in, out)
	case "--multi-sid":
		return runMultiSID(ctx, in, out)
	default:
		return errors.New("invalid arguments")
	}
}

func runSID(ctx context.Context, in io.Reader, out io.Writer) (err error) {
	sid, err := ifacev1.ResolveSIDFromEnv()
	if err != nil {
		return err
	}

	tokenKey, err := readAESKeyLine(in)
	if err != nil {
		return err
	}

	logState := startup.SilenceLogs()
	defer logState.Restore()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	h, err := startHarness(ctx, sid, tokenKey)
	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, h.close())
	}()

	result, err := h.executeSIDFlow(ctx, tokenKey)
	if err != nil {
		return err
	}

	return writeSIDOutputs(out, result)
}

func runMultiSID(ctx context.Context, in io.Reader, out io.Writer) (err error) {
	if _, present := os.LookupEnv(ifacev1.EnvSID); present {
		return errors.New("PANTHEON_SID is forbidden with --multi-sid")
	}

	tokenKey, err := readAESKeyLine(in)
	if err != nil {
		return err
	}

	logState := startup.SilenceLogs()
	defer logState.Restore()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	shared, err := newSharedDemoEnv(tokenKey)
	if err != nil {
		return err
	}

	h1, err := startEndpoint(ctx, shared, multiSIDFirst)
	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, h1.close())
	}()

	h7, err := startEndpoint(ctx, shared, multiSIDSecond)
	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, h7.close())
	}()

	results, err := executeMultiSIDFlow(ctx, shared, tokenKey, h1, h7)
	if err != nil {
		return err
	}

	return writeSIDOutputs(out, results[0], results[1])
}

func writeSIDOutputs(out io.Writer, results ...sidOutput) error {
	var buf bytes.Buffer

	for _, result := range results {
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}

		buf.Write(payload)
		buf.WriteByte('\n')
	}

	_, err := out.Write(buf.Bytes())

	return err
}

func readAESKeyLine(in io.Reader) (string, error) {
	if in == nil {
		return "", errors.New("missing stdin")
	}

	raw, err := io.ReadAll(io.LimitReader(in, aesKeyLen+2))
	if err != nil {
		return "", errors.New("failed to read stdin")
	}

	if len(raw) != aesKeyLen+1 || raw[aesKeyLen] != '\n' {
		return "", errors.New("invalid stdin key format")
	}

	for i := range aesKeyLen {
		b := raw[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return "", errors.New("invalid stdin key characters")
		}
	}

	return string(raw[:aesKeyLen]), nil
}

func randomASCIIKey32() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}

	return hex.EncodeToString(raw[:]), nil
}

func newSharedDemoEnv(tokenKey string) (*sharedDemoEnv, error) {
	uid, err := xid.BuildUID(demoGameID, demoZone)
	if err != nil {
		return nil, err
	}

	sessionKey, err := randomASCIIKey32()
	if err != nil {
		return nil, err
	}

	platformKey, err := randomASCIIKey32()
	if err != nil {
		return nil, err
	}

	profile.Init("lares.account.interface", "DEV", demoColor, uint32(demoZone), "v0.0.1", "accountdemo")

	if err := security.Init(&conf.Secret{
		TokenKey:    tokenKey,
		SessionKey:  sessionKey,
		PlatformKey: platformKey,
	}); err != nil {
		return nil, err
	}

	logs := new(syncBuffer)
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	repo := newMemoryRepo(uid, demoZone, demoColor)

	uc, err := biz.NewAccountUseCase(
		logger,
		domain.NewAccountDomain(logger, repo),
		domain.NewUsernameDomain(logger, repo),
		nil, nil, nil,
	)
	if err != nil {
		return nil, err
	}

	return &sharedDemoEnv{
		uid:    uid,
		repo:   repo,
		uc:     uc,
		logs:   logs,
		logger: logger,
	}, nil
}

func newHTTPServerForSID(shared *sharedDemoEnv, sid ifacev1.ServerID) (*khttp.Server, error) {
	iface, err := ifacev1.NewAccountInterfaceWithScope(shared.logger, shared.uc, sid, ifacev1.AuthorizedColor(demoColor))
	if err != nil {
		return nil, err
	}

	adm := server.NewAdmission()
	adm.Refresh(time.Now(), true)

	hs := server.NewHTTPServer(
		&conf.Label{
			Service: "lares.account.interface",
			Profile: "DEV",
			Color:   demoColor,
			Zone:    uint32(demoZone),
			Version: "v0.0.1",
			Node:    "accountdemo",
		},
		&conf.Server{
			Http: &conf.Server_HTTP{
				Network: "tcp",
				Addr:    "127.0.0.1:0",
				Timeout: durationpb.New(5 * time.Second),
			},
		},
		shared.logger,
		iface,
		nil,
		adm,
	)

	return hs, nil
}

func startEndpoint(ctx context.Context, shared *sharedDemoEnv, sid ifacev1.ServerID) (*demoHarness, error) {
	hs, err := newHTTPServerForSID(shared, sid)
	if err != nil {
		return nil, err
	}

	ep, err := hs.Endpoint()
	if err != nil {
		return nil, err
	}

	h := &demoHarness{
		sid:     int64(sid),
		uid:     shared.uid,
		repo:    shared.repo,
		logs:    shared.logs,
		hs:      hs,
		baseURL: ep.String(),
		httpClient: &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{Proxy: nil},
		},
		done: make(chan error, 1),
	}

	go func() {
		h.done <- hs.Start(ctx)
	}()

	return h, nil
}

func startHarness(ctx context.Context, sid ifacev1.ServerID, tokenKey string) (*demoHarness, error) {
	shared, err := newSharedDemoEnv(tokenKey)
	if err != nil {
		return nil, err
	}

	return startEndpoint(ctx, shared, sid)
}

func (h *demoHarness) close() error {
	if h.closed {
		return nil
	}

	h.closed = true

	if tr, ok := h.httpClient.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	stopErr := h.hs.Stop(stopCtx)
	select {
	case startErr := <-h.done:
		if startErr != nil && !errors.Is(startErr, http.ErrServerClosed) && !errors.Is(startErr, context.Canceled) {
			return errors.Join(stopErr, startErr)
		}
	case <-stopCtx.Done():
		return errors.Join(stopErr, stopCtx.Err())
	}

	return stopErr
}

func (h *demoHarness) postJSON(ctx context.Context, path string, body proto.Message, sidHeaders []string) (int, http.Header, []byte, error) {
	rawBody, err := protojson.Marshal(body)
	if err != nil {
		return 0, nil, nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+path, bytes.NewReader(rawBody))
	if err != nil {
		return 0, nil, nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	for _, val := range sidHeaders {
		req.Header.Add(ifacev1.HeaderSID, val)
	}

	resp, err := h.httpClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, nil, err
	}

	return resp.StatusCode, resp.Header.Clone(), respBody, nil
}

func (h *demoHarness) verifyRejectedBeforeRepo(ctx context.Context, path string, body proto.Message, headerSets [][]string) error {
	for _, hdrs := range headerSets {
		beforeCreates, beforeLookups := h.repo.counts()

		code, respHdr, _, err := h.postJSON(ctx, path, body, hdrs)
		if err != nil {
			return err
		}

		afterCreates, afterLookups := h.repo.counts()

		if code != http.StatusBadRequest {
			return fmt.Errorf("expected 400 on %s, got %d", path, code)
		}

		if respHdr.Get(ifacev1.HeaderSID) != "" {
			return fmt.Errorf("unexpected %s header on rejected %s", ifacev1.HeaderSID, path)
		}

		if afterCreates != beforeCreates || afterLookups != beforeLookups {
			return fmt.Errorf("rejected %s touched repository", path)
		}
	}

	return nil
}

func (h *demoHarness) verifyIssuedToken(cipher *aes.Cipher, encoded string) error {
	if encoded == "" {
		return errors.New("empty issued token")
	}

	rawCipher, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		return err
	}

	plain, err := cipher.Decrypt(rawCipher)
	if err != nil {
		return err
	}

	var token gatev1.AuthToken
	if err := proto.Unmarshal(plain, &token); err != nil {
		return err
	}

	if token.AccountId != h.uid || token.Color != demoColor || token.ServerId != h.sid ||
		token.Location != int32(demoZone) || token.Status != gatev1.OnlineStatus_ONLINE_STATUS_GATE {
		return errors.New("issued token claims mismatch")
	}

	return nil
}

func (h *demoHarness) badSIDHeaders() [][]string {
	sidText := strconv.FormatInt(h.sid, 10)
	wrongSID := int64(1)

	if h.sid == 1 {
		wrongSID = int64(multiSIDSecond)
	}

	wrongText := strconv.FormatInt(wrongSID, 10)

	return [][]string{
		{wrongText},
		{sidText, sidText},
		{"0" + sidText},
		{"0"},
		{""},
	}
}

func (h *demoHarness) postAccepted(ctx context.Context, path string, req, resp proto.Message, sidText string) error {
	code, hdr, body, err := h.postJSON(ctx, path, req, []string{sidText})
	if err != nil {
		return err
	}

	if code != http.StatusOK || hdr.Get(ifacev1.HeaderSID) != sidText {
		return fmt.Errorf("request %s failed with status %d", path, code)
	}

	return protojson.Unmarshal(body, resp)
}

func (h *demoHarness) registerOnce(ctx context.Context, cipher *aes.Cipher) ([]string, error) {
	sidText := strconv.FormatInt(h.sid, 10)
	badHeaders := h.badSIDHeaders()

	regReq := &interfacev1.UsernameRegisterRequest{
		Username: demoUsername,
		Password: demoPassword,
		Color:    demoColor,
	}
	if err := h.verifyRejectedBeforeRepo(ctx, "/accounts/v1/username/register", regReq, badHeaders); err != nil {
		return nil, err
	}

	wrongColorReg := &interfacev1.UsernameRegisterRequest{
		Username: demoUsername,
		Password: demoPassword,
		Color:    "green",
	}
	if err := h.verifyRejectedBeforeRepo(ctx, "/accounts/v1/username/register", wrongColorReg, [][]string{{sidText}}); err != nil {
		return nil, err
	}

	var regResp interfacev1.UsernameRegisterResponse
	if err := h.postAccepted(ctx, "/accounts/v1/username/register", regReq, &regResp, sidText); err != nil {
		return nil, err
	}

	regInfo := regResp.GetInfo()
	if regInfo == nil || !regInfo.GetRegister() {
		return nil, errors.New("expected register=true")
	}

	decodedUID, err := xid.DecodeID(regInfo.GetAccountId())
	if err != nil || decodedUID != h.uid {
		return nil, errors.New("decoded register account id mismatch")
	}

	if err := h.verifyIssuedToken(cipher, regInfo.GetToken()); err != nil {
		return nil, err
	}

	return []string{regInfo.GetToken(), regInfo.GetSession()}, nil
}

func (h *demoHarness) loginAndReissue(ctx context.Context, cipher *aes.Cipher) (sidOutput, []string, error) {
	sidText := strconv.FormatInt(h.sid, 10)
	badHeaders := h.badSIDHeaders()

	loginReq := &interfacev1.UsernameLoginRequest{
		Username: demoUsername,
		Password: demoPassword,
		Color:    demoColor,
	}
	if err := h.verifyRejectedBeforeRepo(ctx, "/accounts/v1/username/login", loginReq, badHeaders); err != nil {
		return sidOutput{}, nil, err
	}

	wrongColorLogin := &interfacev1.UsernameLoginRequest{
		Username: demoUsername,
		Password: demoPassword,
		Color:    "green",
	}
	if err := h.verifyRejectedBeforeRepo(ctx, "/accounts/v1/username/login", wrongColorLogin, [][]string{{sidText}}); err != nil {
		return sidOutput{}, nil, err
	}

	var loginResp interfacev1.UsernameLoginResponse
	if err := h.postAccepted(ctx, "/accounts/v1/username/login", loginReq, &loginResp, sidText); err != nil {
		return sidOutput{}, nil, err
	}

	loginInfo := loginResp.GetInfo()
	if loginInfo == nil || loginInfo.GetRegister() {
		return sidOutput{}, nil, errors.New("unexpected login response")
	}

	decodedUID, err := xid.DecodeID(loginInfo.GetAccountId())
	if err != nil || decodedUID != h.uid {
		return sidOutput{}, nil, errors.New("decoded account id mismatch")
	}

	loginToken := loginInfo.GetToken()
	if err := h.verifyIssuedToken(cipher, loginToken); err != nil {
		return sidOutput{}, nil, err
	}

	tokenReq := &interfacev1.TokenRequest{
		AccountId: loginInfo.GetAccountId(),
		Session:   loginInfo.GetSession(),
		Color:     demoColor,
	}
	if err := h.verifyRejectedBeforeRepo(ctx, "/accounts/v1/token", tokenReq, badHeaders); err != nil {
		return sidOutput{}, nil, err
	}

	wrongColorTok := &interfacev1.TokenRequest{
		AccountId: loginInfo.GetAccountId(),
		Session:   loginInfo.GetSession(),
		Color:     "green",
	}
	if err := h.verifyRejectedBeforeRepo(ctx, "/accounts/v1/token", wrongColorTok, [][]string{{sidText}}); err != nil {
		return sidOutput{}, nil, err
	}

	var tokenResp interfacev1.TokenResponse
	if err := h.postAccepted(ctx, "/accounts/v1/token", tokenReq, &tokenResp, sidText); err != nil {
		return sidOutput{}, nil, err
	}

	reissuedToken := tokenResp.GetToken()
	if reissuedToken == "" || reissuedToken == loginToken {
		return sidOutput{}, nil, errors.New("reissued token invalid")
	}

	if err := h.verifyIssuedToken(cipher, reissuedToken); err != nil {
		return sidOutput{}, nil, err
	}

	out := sidOutput{
		UID:           h.uid,
		Color:         demoColor,
		SID:           h.sid,
		LoginToken:    loginToken,
		ReissuedToken: reissuedToken,
	}

	secrets := []string{
		loginInfo.GetSession(),
		tokenResp.GetSession(),
		loginToken,
		reissuedToken,
	}

	return out, secrets, nil
}

func verifyNoSecretLeaks(logDump string, secrets []string) error {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(logDump, secret) {
			return errors.New("secret leaked into HTTP logs")
		}
	}

	return nil
}

func (h *demoHarness) executeSIDFlow(ctx context.Context, tokenKey string) (sidOutput, error) {
	cipher, err := aes.NewAESCipher([]byte(tokenKey))
	if err != nil {
		return sidOutput{}, err
	}

	regSecrets, err := h.registerOnce(ctx, cipher)
	if err != nil {
		return sidOutput{}, err
	}

	out, loginSecrets, err := h.loginAndReissue(ctx, cipher)
	if err != nil {
		return sidOutput{}, err
	}

	creates, _ := h.repo.counts()
	if creates != 1 {
		return sidOutput{}, errors.New("unexpected account create count")
	}

	secrets := make([]string, 0, 2+len(regSecrets)+len(loginSecrets))
	secrets = append(secrets, tokenKey, demoPassword)
	secrets = append(secrets, regSecrets...)
	secrets = append(secrets, loginSecrets...)

	if err := verifyNoSecretLeaks(h.logs.String(), secrets); err != nil {
		return sidOutput{}, err
	}

	return out, nil
}

func executeMultiSIDFlow(ctx context.Context, shared *sharedDemoEnv, tokenKey string, h1, h7 *demoHarness) ([2]sidOutput, error) {
	if shared == nil || h1 == nil || h7 == nil || h1.repo != shared.repo || h7.repo != shared.repo {
		return [2]sidOutput{}, errors.New("multi-sid requires shared repository")
	}

	if h1.sid != int64(multiSIDFirst) || h7.sid != int64(multiSIDSecond) {
		return [2]sidOutput{}, errors.New("unexpected multi-sid target order")
	}

	cipher, err := aes.NewAESCipher([]byte(tokenKey))
	if err != nil {
		return [2]sidOutput{}, err
	}

	regSecrets, err := h1.registerOnce(ctx, cipher)
	if err != nil {
		return [2]sidOutput{}, err
	}

	out1, secrets1, err := h1.loginAndReissue(ctx, cipher)
	if err != nil {
		return [2]sidOutput{}, err
	}

	out7, secrets7, err := h7.loginAndReissue(ctx, cipher)
	if err != nil {
		return [2]sidOutput{}, err
	}

	creates, _ := shared.repo.counts()
	if creates != 1 {
		return [2]sidOutput{}, errors.New("multi-sid must register shared account exactly once")
	}

	if out1.UID != shared.uid || out7.UID != shared.uid ||
		out1.Color != demoColor || out7.Color != demoColor ||
		out1.SID != int64(multiSIDFirst) || out7.SID != int64(multiSIDSecond) {
		return [2]sidOutput{}, errors.New("multi-sid output metadata mismatch")
	}

	seenTokens := map[string]struct{}{
		out1.LoginToken:    {},
		out1.ReissuedToken: {},
		out7.LoginToken:    {},
		out7.ReissuedToken: {},
	}
	if len(seenTokens) != 4 {
		return [2]sidOutput{}, errors.New("multi-sid tokens must be distinct")
	}

	secrets := make([]string, 0, 2+len(regSecrets)+len(secrets1)+len(secrets7))
	secrets = append(secrets, tokenKey, demoPassword)
	secrets = append(secrets, regSecrets...)
	secrets = append(secrets, secrets1...)
	secrets = append(secrets, secrets7...)

	if err := verifyNoSecretLeaks(shared.logs.String(), secrets); err != nil {
		return [2]sidOutput{}, err
	}

	return [2]sidOutput{out1, out7}, nil
}
