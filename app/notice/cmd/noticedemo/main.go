package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	adminbiz "github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	adv1 "github.com/go-pantheon/lares/app/notice/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	httpbiz "github.com/go-pantheon/lares/app/notice/internal/http/biz"
	ifacev1 "github.com/go-pantheon/lares/app/notice/internal/http/service/v1"
	"github.com/go-pantheon/lares/app/notice/internal/server"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/notice/interface/notice/v1"
	"github.com/go-pantheon/lares/internal/admission"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	demoNoticeID        = int64(1)
	demoNoticeTitle     = "维护公告"
	demoPayloadMarker   = "synthetic-notice-payload-marker"
	demoQueryMarker     = "synthetic-notice-query-marker"
	demoClientMarker    = "synthetic-notice-client-marker"
	demoHTTPRawMarker   = "synthetic-http-raw-error-marker"
	demoStoreErrMarker  = "synthetic-notice-store-error-marker"
	demoHTTPPanicMarker = "synthetic-http-panic-error-marker"
	demoAdminRawMarker  = "synthetic-grpc-raw-error-marker"
	noticeLogModule     = "notice/interface/v1/notice"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "公告演示失败：", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) (err error) {
	if len(args) != 0 {
		return errors.New("用法：lares-notice")
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	h, err := startHarness(ctx)
	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, h.close())
	}()

	if err = h.verifyInitialRejection(ctx); err != nil {
		return err
	}

	if _, err = fmt.Fprintln(out, "未就绪时 HTTP 公告查询与 gRPC 管理读均被拒绝。"); err != nil {
		return err
	}

	if err = h.verifyRecovery(ctx); err != nil {
		return err
	}

	if _, err = fmt.Fprintln(out, "健康探测恢复后 HTTP 公告查询与 gRPC 管理读均成功。"); err != nil {
		return err
	}

	if err = h.verifyLogSanitization(ctx); err != nil {
		return err
	}

	if _, err = fmt.Fprintln(out, "日志脱敏核对通过，未泄露模拟敏感内容或原始错误。"); err != nil {
		return err
	}

	if err = h.verifyNoticeListObservability(ctx); err != nil {
		return err
	}

	if _, err = fmt.Fprintln(out, "公告空表、查询失败与恢复核对通过"); err != nil {
		return err
	}

	if err = h.verifyDrain(ctx); err != nil {
		return err
	}

	if _, err = fmt.Fprintln(out, "在途请求排空期间拒绝新请求，关闭连接后状态为 drained。"); err != nil {
		return err
	}

	if err = ctx.Err(); err != nil {
		return err
	}

	_, err = fmt.Fprintln(out, "NOTICE_OK")

	return err
}

type demoHarness struct {
	gate       *admission.Admission
	repo       *memoryRepo
	logs       *syncBuffer
	hs         *khttp.Server
	gs         *kgrpc.Server
	httpAddr   string
	httpClient *http.Client
	grpcConn   *grpc.ClientConn
	admin      adminv1.NoticeAdminClient
	done       chan error
	closed     bool
}

func defaultDemoNotice() *adminbiz.Notice {
	now := time.Now()

	return &adminbiz.Notice{
		Id:        demoNoticeID,
		Title:     demoNoticeTitle,
		Content:   demoPayloadMarker,
		Sort:      10,
		StartTime: now.Add(-time.Hour),
		EndTime:   now.Add(time.Hour),
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func startHarness(ctx context.Context) (*demoHarness, error) {
	return startHarnessWithLevel(ctx, slog.LevelInfo)
}

func startHarnessWithLevel(ctx context.Context, level slog.Level) (*demoHarness, error) {
	repo := newMemoryRepo(defaultDemoNotice())

	logs := new(syncBuffer)
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: level}))
	gate := admission.NewNotice()

	httpUC := httpbiz.NewNoticeUseCase(repo, logger)
	adminUC := adminbiz.NewNoticeUseCase(repo, logger)
	noticeIface := ifacev1.NewNoticeInterface(logger, httpUC)
	noticeAdmin := adv1.NewNoticeAdmin(logger, adminUC)

	label := &conf.Label{
		Service: "lares.notice.interface",
		Profile: "prod",
		Version: "demo",
		Color:   "local",
		Node:    "noticedemo",
	}
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
		Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
	}

	hs := server.NewHTTPServer(label, cfg, logger, noticeIface, noticeAdmin, gate)
	gs := server.NewGRPCServer(cfg, logger, noticeAdmin, gate)

	hu, err := hs.Endpoint()
	if err != nil {
		return nil, err
	}

	gu, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}

	done := make(chan error, 2)

	go func() { done <- hs.Start(ctx) }()
	go func() { done <- gs.Start(ctx) }()

	conn, err := grpc.NewClient(
		"passthrough:///"+gu.Host,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		stopErr := stopServers(hs, gs, done)
		return nil, errors.Join(err, stopErr)
	}

	return &demoHarness{
		gate:       gate,
		repo:       repo,
		logs:       logs,
		hs:         hs,
		gs:         gs,
		httpAddr:   "http://" + hu.Host,
		httpClient: &http.Client{Transport: &http.Transport{}},
		grpcConn:   conn,
		admin:      adminv1.NewNoticeAdminClient(conn),
		done:       done,
	}, nil
}

func (h *demoHarness) close() error {
	if h.closed {
		return nil
	}

	h.closed = true
	h.httpClient.CloseIdleConnections()

	var connErr error

	if h.grpcConn != nil {
		connErr = h.grpcConn.Close()
		h.grpcConn = nil
	}

	return errors.Join(connErr, stopServers(h.hs, h.gs, h.done))
}

func stopServers(hs *khttp.Server, gs *kgrpc.Server, done <-chan error) error {
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	return errors.Join(hs.Stop(stopCtx), gs.Stop(stopCtx), <-done, <-done)
}

func (h *demoHarness) closeClientConnections() error {
	h.httpClient.CloseIdleConnections()

	if h.grpcConn == nil {
		return nil
	}

	err := h.grpcConn.Close()
	h.grpcConn = nil

	return err
}

func (h *demoHarness) verifyInitialRejection(ctx context.Context) error {
	if st := h.gate.Status(); st.State != "starting" {
		return fmt.Errorf("初始门禁状态为 %q，预期 starting", st.State)
	}

	if code := readyStatus(h.gate); code != http.StatusServiceUnavailable {
		return fmt.Errorf("未就绪 /readyz 返回 %d，预期 503", code)
	}

	offset := h.logs.len()

	if err := h.expectRejected(ctx, h.httpClient); err != nil {
		return err
	}

	if err := expectNoNoticeResult(h.logs.since(offset)); err != nil {
		return fmt.Errorf("未就绪拒绝产生了业务结果日志：%w", err)
	}

	httpCalls, adminCalls := h.repo.callCounts()
	if httpCalls != 0 || adminCalls != 0 {
		return fmt.Errorf("未就绪请求穿透至内存仓：http=%d, admin=%d", httpCalls, adminCalls)
	}

	return nil
}

func (h *demoHarness) verifyRecovery(ctx context.Context) error {
	h.gate.Refresh(time.Now(), true)

	if st := h.gate.Status(); st.State != "ready" {
		return fmt.Errorf("恢复后门禁状态为 %q，预期 ready", st.State)
	}

	if code := readyStatus(h.gate); code != http.StatusOK {
		return fmt.Errorf("就绪 /readyz 返回 %d，预期 200", code)
	}

	if err := h.expectHealthyReads(ctx, "/notices/v1/list?token="+demoQueryMarker); err != nil {
		return err
	}

	h.gate.Refresh(time.Now(), false)

	if st := h.gate.Status(); st.State != "unavailable" {
		return fmt.Errorf("健康探测失败后状态为 %q，预期 unavailable", st.State)
	}

	if code := readyStatus(h.gate); code != http.StatusServiceUnavailable {
		return fmt.Errorf("失活 /readyz 返回 %d，预期 503", code)
	}

	if err := h.expectRejected(ctx, h.httpClient); err != nil {
		return err
	}

	h.gate.Refresh(time.Now(), true)

	if st := h.gate.Status(); st.State != "ready" {
		return fmt.Errorf("二次恢复后状态为 %q，预期 ready", st.State)
	}

	return h.expectHealthyReads(ctx, "/notices/v1/list")
}

func (h *demoHarness) verifyLogSanitization(ctx context.Context) error {
	h.repo.setErrors(
		errors.New("db fail: "+demoHTTPRawMarker),
		xerrors.APIDBFailed(demoAdminRawMarker).WithCause(errors.New("db fail: "+demoAdminRawMarker)),
	)

	defer h.repo.setErrors(nil, nil)

	offset := h.logs.len()

	reply, body, err := h.getNoticeList(ctx, "/notices/v1/list?token="+demoQueryMarker)
	if err != nil {
		return err
	}

	if reply.Code != interfacev1.NoticeListResponse_CODE_SUCCEEDED || len(reply.List) != 0 {
		return fmt.Errorf("HTTP 模拟存储失败未保持兼容空表：code=%v len=%d", reply.Code, len(reply.List))
	}

	if err := checkSanitizedText("HTTP 存储失败响应", string(body), demoHTTPRawMarker, demoQueryMarker, demoClientMarker, demoPayloadMarker); err != nil {
		return err
	}

	if err := expectSingleNoticeResult(h.logs.since(offset), "ERROR", "store_error", "notice list failed"); err != nil {
		return fmt.Errorf("HTTP 存储失败业务日志异常：%w", err)
	}

	h.repo.setHTTPPanic("panic: " + demoHTTPPanicMarker)

	defer h.repo.setHTTPPanic("")

	offset = h.logs.len()

	errStatus, errBody, err := h.httpGetWithHeader(ctx, h.httpClient, "/notices/v1/list?token="+demoQueryMarker, demoClientMarker)
	if err != nil {
		return err
	}

	if errStatus != http.StatusInternalServerError {
		return fmt.Errorf("HTTP 模拟异常恢复返回 %d，预期 500", errStatus)
	}

	if err := checkSanitizedText("HTTP 错误响应", string(errBody), demoHTTPPanicMarker, demoHTTPRawMarker, demoQueryMarker, demoClientMarker, demoPayloadMarker); err != nil {
		return err
	}

	if err := expectNoNoticeResult(h.logs.since(offset)); err != nil {
		return fmt.Errorf("HTTP 异常恢复产生了业务结果日志：%w", err)
	}

	_, rpcErr := h.admin.GetById(ctx, &adminv1.GetByIdRequest{Id: demoNoticeID})
	if status.Code(rpcErr) == codes.OK {
		return errors.New("gRPC 模拟存储失败未返回错误")
	}

	if err := checkSanitizedText("gRPC 错误响应", rpcErr.Error()+" "+status.Convert(rpcErr).Message(), demoAdminRawMarker, demoPayloadMarker); err != nil {
		return err
	}

	return checkSanitizedLogs(
		h.logs.String(),
		demoPayloadMarker,
		demoQueryMarker,
		demoClientMarker,
		demoHTTPRawMarker,
		demoHTTPPanicMarker,
		demoAdminRawMarker,
	)
}

func (h *demoHarness) verifyNoticeListObservability(ctx context.Context) error {
	defer func() {
		h.repo.setErrors(nil, nil)
		h.repo.setNotices(defaultDemoNotice())
	}()

	path := "/notices/v1/list?token=" + demoQueryMarker
	forbidden := []string{demoStoreErrMarker, demoPayloadMarker, demoQueryMarker, demoClientMarker}

	// 1. Normal empty table: HTTP 200, CODE_SUCCEEDED, empty list, INFO notice_result=empty.
	h.repo.setErrors(nil, nil)
	h.repo.setNotices()

	offset := h.logs.len()

	emptyReply, emptyBody, err := h.getNoticeList(ctx, path)
	if err != nil {
		return err
	}

	if emptyReply.Code != interfacev1.NoticeListResponse_CODE_SUCCEEDED || len(emptyReply.List) != 0 {
		return fmt.Errorf("空表查询响应异常：code=%v len=%d", emptyReply.Code, len(emptyReply.List))
	}

	emptyLogs := h.logs.since(offset)
	if err := expectSingleNoticeResult(emptyLogs, "INFO", "empty", ""); err != nil {
		return fmt.Errorf("空表查询业务日志异常：%w", err)
	}

	if err := checkSanitizedText("空表查询日志", emptyLogs, forbidden...); err != nil {
		return err
	}

	// 2. Store failure (with data present to verify error priority): identical compatible response,
	// ERROR notice list failed + notice_result=store_error, zero leak.
	h.repo.setNotices(defaultDemoNotice())
	h.repo.setErrors(errors.New("store fail: "+demoStoreErrMarker), nil)

	offset = h.logs.len()

	errReply, errBody, err := h.getNoticeList(ctx, path)
	if err != nil {
		return err
	}

	if !proto.Equal(emptyReply, errReply) || string(emptyBody) != string(errBody) {
		return errors.New("存储失败响应与正常空表兼容响应不一致")
	}

	if err := checkSanitizedText("存储失败响应", string(errBody), forbidden...); err != nil {
		return err
	}

	errLogs := h.logs.since(offset)
	if err := expectSingleNoticeResult(errLogs, "ERROR", "store_error", "notice list failed"); err != nil {
		return fmt.Errorf("存储失败业务日志异常：%w", err)
	}

	if err := checkSanitizedText("存储失败日志", errLogs, forbidden...); err != nil {
		return err
	}

	// 3. Recovery with notice data: HTTP 200 with notice item, INFO notice_result=available, zero leak.
	h.repo.setErrors(nil, nil)

	offset = h.logs.len()

	availReply, _, err := h.getNoticeList(ctx, path)
	if err != nil {
		return err
	}

	if availReply.Code != interfacev1.NoticeListResponse_CODE_SUCCEEDED || len(availReply.List) != 1 ||
		availReply.List[0].Title != demoNoticeTitle || availReply.List[0].Content != demoPayloadMarker {
		return fmt.Errorf("故障恢复后公告内容异常：code=%v len=%d", availReply.Code, len(availReply.List))
	}

	availLogs := h.logs.since(offset)
	if err := expectSingleNoticeResult(availLogs, "INFO", "available", ""); err != nil {
		return fmt.Errorf("故障恢复业务日志异常：%w", err)
	}

	return checkSanitizedText("故障恢复日志", availLogs, forbidden...)
}

func (h *demoHarness) verifyDrain(ctx context.Context) error {
	if h.gate.Drain("wrong-generation-id") {
		return errors.New("错误代际 ID 触发了排空")
	}

	release := make(chan struct{})
	httpBlock := newBlocker(release)
	adminBlock := newBlocker(release)

	h.repo.setBlockers(httpBlock, adminBlock)

	defer h.repo.setBlockers(nil, nil)

	httpDone := make(chan error, 1)
	grpcDone := make(chan error, 1)

	go func() {
		httpDone <- h.expectHTTPNotice(ctx, "/notices/v1/list")
	}()

	go func() {
		grpcDone <- h.expectAdminByID(ctx)
	}()

	if err := waitBothEntered(ctx, httpBlock.entered, adminBlock.entered); err != nil {
		close(release)
		return err
	}

	before := h.gate.Status()
	if before.State != "ready" || before.Inflight != 2 || before.Connections < 2 {
		close(release)
		return fmt.Errorf("在途状态异常：%+v", before)
	}

	if !h.gate.Drain(h.gate.ID()) {
		close(release)
		return errors.New("本代 ID 未触发排空")
	}

	draining := h.gate.Status()
	if draining.State != "draining" || draining.Inflight != 2 {
		close(release)
		return fmt.Errorf("排空状态异常：%+v", draining)
	}

	if code := readyStatus(h.gate); code != http.StatusServiceUnavailable {
		close(release)
		return fmt.Errorf("排空期间 /readyz 返回 %d，预期 503", code)
	}

	h.gate.Refresh(time.Now(), true)

	if st := h.gate.Status(); st.State != "draining" {
		close(release)
		return fmt.Errorf("排空期间刷新恢复了状态：%q", st.State)
	}

	probeClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	rejectErr := h.expectRejected(ctx, probeClient)

	close(release)

	if err := errors.Join(rejectErr, <-httpDone, <-grpcDone); err != nil {
		return err
	}

	if err := h.closeClientConnections(); err != nil {
		return err
	}

	if err := h.gate.Stop(ctx); err != nil {
		return fmt.Errorf("等待排空失败：%w", err)
	}

	want := admission.Status{ID: h.gate.ID(), State: "drained", Inflight: 0, Connections: 0}
	if got := h.gate.Status(); got != want {
		return fmt.Errorf("排空终态为 %+v，预期 %+v", got, want)
	}

	return nil
}

func waitBothEntered(ctx context.Context, first, second <-chan struct{}) error {
	for _, ch := range []<-chan struct{}{first, second} {
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("等待在途请求进入业务层超时：%w", ctx.Err())
		}
	}

	return nil
}

func (h *demoHarness) expectRejected(ctx context.Context, client *http.Client) error {
	statusCode, _, err := h.httpGet(ctx, client, "/notices/v1/list")
	if err != nil {
		return err
	}

	if statusCode != http.StatusServiceUnavailable {
		return fmt.Errorf("HTTP 公告查询返回 %d，预期 503", statusCode)
	}

	_, err = h.admin.GetList(ctx, &adminv1.GetListRequest{Page: 1, PageSize: 10})
	if code := status.Code(err); code != codes.Unavailable {
		return fmt.Errorf("gRPC 管理查询返回 %s，预期 %s", code, codes.Unavailable)
	}

	return nil
}

func (h *demoHarness) expectHealthyReads(ctx context.Context, path string) error {
	if err := h.expectHTTPNotice(ctx, path); err != nil {
		return err
	}

	resp, err := h.admin.GetList(ctx, &adminv1.GetListRequest{Page: 1, PageSize: 10})
	if err != nil {
		return fmt.Errorf("gRPC GetList 失败：%w", err)
	}

	if resp.Total != 1 || len(resp.List) != 1 || resp.List[0].Title != demoNoticeTitle || resp.List[0].Content != demoPayloadMarker {
		return fmt.Errorf("gRPC GetList 内容不符：total=%d len=%d", resp.Total, len(resp.List))
	}

	return h.expectAdminByID(ctx)
}

func (h *demoHarness) expectAdminByID(ctx context.Context) error {
	resp, err := h.admin.GetById(ctx, &adminv1.GetByIdRequest{Id: demoNoticeID})
	if err != nil {
		return fmt.Errorf("gRPC GetById 失败：%w", err)
	}

	if resp.Item == nil || resp.Item.Id != demoNoticeID || resp.Item.Title != demoNoticeTitle || resp.Item.Content != demoPayloadMarker {
		return fmt.Errorf("gRPC GetById 返回内容不符：%+v", resp.Item)
	}

	return nil
}

func (h *demoHarness) expectHTTPNotice(ctx context.Context, path string) error {
	statusCode, body, err := h.httpGet(ctx, h.httpClient, path)
	if err != nil {
		return err
	}

	if statusCode != http.StatusOK {
		return fmt.Errorf("HTTP 公告查询返回 %d，预期 200", statusCode)
	}

	var reply interfacev1.NoticeListResponse
	if err := protojson.Unmarshal(body, &reply); err != nil {
		return fmt.Errorf("解析 HTTP 公告响应失败：%w", err)
	}

	if reply.Code != interfacev1.NoticeListResponse_CODE_SUCCEEDED || len(reply.List) != 1 ||
		reply.List[0].Title != demoNoticeTitle || reply.List[0].Content != demoPayloadMarker {
		return fmt.Errorf("HTTP 公告响应内容不符：code=%v len=%d", reply.Code, len(reply.List))
	}

	return nil
}

func (h *demoHarness) getNoticeList(ctx context.Context, path string) (*interfacev1.NoticeListResponse, []byte, error) {
	statusCode, body, err := h.httpGetWithHeader(ctx, h.httpClient, path, demoClientMarker)
	if err != nil {
		return nil, nil, err
	}

	if statusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP 公告查询返回 %d，预期 200", statusCode)
	}

	var reply interfacev1.NoticeListResponse
	if err := protojson.Unmarshal(body, &reply); err != nil {
		return nil, nil, fmt.Errorf("解析 HTTP 公告响应失败：%w", err)
	}

	return &reply, body, nil
}

func (h *demoHarness) httpGet(ctx context.Context, client *http.Client, path string) (int, []byte, error) {
	return h.httpGetWithHeader(ctx, client, path, "")
}

func (h *demoHarness) httpGetWithHeader(ctx context.Context, client *http.Client, path, clientMarker string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.httpAddr+path, http.NoBody)
	if err != nil {
		return 0, nil, err
	}

	if clientMarker != "" {
		req.Header.Set("X-Client-Marker", clientMarker)
	}

	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}

	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()

	if err := errors.Join(readErr, closeErr); err != nil {
		return 0, nil, err
	}

	return resp.StatusCode, body, nil
}

type noticeLogEntry struct {
	Level        string `json:"level"`
	Msg          string `json:"msg"`
	Module       string `json:"module"`
	NoticeResult string `json:"notice_result"`
}

func parseNoticeResults(raw string) ([]noticeLogEntry, error) {
	var results []noticeLogEntry

	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}

		var entry noticeLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, fmt.Errorf("解析 JSON 日志失败：%w", err)
		}

		if entry.NoticeResult != "" {
			results = append(results, entry)
		}
	}

	return results, nil
}

func expectSingleNoticeResult(raw, wantLevel, wantResult, wantMsg string) error {
	entries, err := parseNoticeResults(raw)
	if err != nil {
		return err
	}

	if len(entries) != 1 {
		return fmt.Errorf("业务结果日志条数为 %d，预期 1", len(entries))
	}

	entry := entries[0]
	if entry.Module != noticeLogModule || entry.Level != wantLevel || entry.NoticeResult != wantResult {
		return fmt.Errorf("业务日志字段不符：%+v，预期 level=%s notice_result=%s", entry, wantLevel, wantResult)
	}

	if wantMsg != "" && entry.Msg != wantMsg {
		return fmt.Errorf("业务日志消息为 %q，预期 %q", entry.Msg, wantMsg)
	}

	if wantLevel == "INFO" && entry.Msg == "notice list failed" {
		return errors.New("正常业务日志误用失败消息")
	}

	return nil
}

func expectNoNoticeResult(raw string) error {
	entries, err := parseNoticeResults(raw)
	if err != nil {
		return err
	}

	if len(entries) != 0 {
		return fmt.Errorf("非业务路径意外输出 %d 条 notice_result 日志", len(entries))
	}

	return nil
}

func readyStatus(gate *admission.Admission) int {
	rec := newStatusRecorder()
	gate.Ready(rec, nil)

	return rec.code
}

func checkSanitizedLogs(output string, forbidden ...string) error {
	if strings.TrimSpace(output) == "" {
		return errors.New("未捕获到服务端请求日志")
	}

	return checkSanitizedText("服务端日志", output, forbidden...)
}

func checkSanitizedText(label, output string, forbidden ...string) error {
	for _, marker := range forbidden {
		if strings.Contains(output, marker) {
			return fmt.Errorf("%s包含未脱敏标记 %q", label, marker)
		}
	}

	return nil
}
