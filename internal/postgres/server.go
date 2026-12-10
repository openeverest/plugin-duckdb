package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/openeverest/plugin-duckdb/internal/query"
)

const (
	defaultUsername = "openeverest"
	maxStartupWait  = 10 * time.Second
	maxMessageSize  = 1024 * 1024
)

var parameterMarker = regexp.MustCompile(`\$(\d+)`)

type ServerConfig struct {
	Handler   http.Handler
	Token     string
	Username  string
	TLSConfig *tls.Config
}

type Server struct {
	config ServerConfig

	mu        sync.Mutex
	listener  net.Listener
	conns     map[net.Conn]struct{}
	active    map[uint32]*session
	processID uint32
	closing   bool
}

type session struct {
	server *Server
	secret uint32
	cancel context.CancelFunc
}

type connectionState struct {
	backend    *pgproto3.Backend
	statements map[string]preparedStatement
	portals    map[string]preparedPortal
}

type preparedStatement struct {
	SQL           string
	ParameterOIDs []uint32
}

type preparedPortal struct {
	statement         preparedStatement
	parameters        []any
	resultFormatCodes []int16
	result            *query.Result
	rowOffset         int
	described         bool
}

func NewServer(config ServerConfig) (*Server, error) {
	if config.Handler == nil {
		return nil, fmt.Errorf("query handler is required")
	}
	if config.Token == "" {
		return nil, fmt.Errorf("query authentication token is required")
	}
	if config.Username == "" {
		config.Username = defaultUsername
	}
	return &Server{
		config: config,
		conns:  make(map[net.Conn]struct{}),
		active: make(map[uint32]*session),
	}, nil
}

func (s *Server) ListenAndServe(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	return s.Serve(listener)
}

func (s *Server) Serve(listener net.Listener) error {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		_ = listener.Close()
		return net.ErrClosed
	}
	s.listener = listener
	s.mu.Unlock()

	for {
		conn, err := listener.Accept()
		if err != nil {
			s.mu.Lock()
			closing := s.closing
			s.mu.Unlock()
			if closing || errors.Is(err, net.ErrClosed) {
				return net.ErrClosed
			}
			return err
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		go s.serveConn(conn)
	}
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	listener := s.listener
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()

	if listener != nil {
		_ = listener.Close()
	}
	if len(conns) == 0 {
		return nil
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			s.mu.Lock()
			remaining := len(s.conns)
			s.mu.Unlock()
			if remaining == 0 {
				close(done)
				return
			}
			<-ticker.C
		}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		cancels := make([]context.CancelFunc, 0, len(s.active))
		for _, active := range s.active {
			if active.cancel != nil {
				cancels = append(cancels, active.cancel)
			}
		}
		s.mu.Unlock()
		for _, cancel := range cancels {
			cancel()
		}
		for _, conn := range conns {
			_ = conn.Close()
		}
		return ctx.Err()
	}
}

func (s *Server) serveConn(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	if err := conn.SetReadDeadline(time.Now().Add(maxStartupWait)); err != nil {
		return
	}
	backend := pgproto3.NewBackend(conn, conn)
	backend.SetMaxBodyLen(maxMessageSize)
	message, err := backend.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if cancel, ok := message.(*pgproto3.CancelRequest); ok {
		s.cancel(cancel.ProcessID, cancel.SecretKey)
		return
	}
	if _, ok := message.(*pgproto3.SSLRequest); ok {
		if s.config.TLSConfig == nil {
			if _, err := conn.Write([]byte{'N'}); err != nil {
				return
			}
			message, err = backend.ReceiveStartupMessage()
			if err != nil {
				return
			}
		} else {
			if _, err := conn.Write([]byte{'S'}); err != nil {
				return
			}
			tlsConn := tls.Server(conn, s.config.TLSConfig.Clone())
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			backend = pgproto3.NewBackend(tlsConn, tlsConn)
			backend.SetMaxBodyLen(maxMessageSize)
			message, err = backend.ReceiveStartupMessage()
			if err != nil {
				return
			}
		}
	} else if s.config.TLSConfig != nil {
		backend.Send(&pgproto3.ErrorResponse{
			Severity:            "FATAL",
			SeverityUnlocalized: "FATAL",
			Code:                "28000",
			Message:             "SSL is required",
		})
		_ = backend.Flush()
		return
	}
	startup, ok := message.(*pgproto3.StartupMessage)
	if !ok {
		s.writeStartupError(backend, "08P01", "unsupported startup message")
		return
	}
	if startup.Parameters["user"] != s.config.Username {
		backend.Send(&pgproto3.AuthenticationCleartextPassword{})
		_ = backend.Flush()
		_, _ = backend.Receive()
		s.writeStartupError(backend, "28P01", "invalid username or password")
		return
	}

	backend.Send(&pgproto3.AuthenticationCleartextPassword{})
	if err := backend.Flush(); err != nil {
		return
	}
	passwordMessage, err := backend.Receive()
	if err != nil {
		return
	}
	password, ok := passwordMessage.(*pgproto3.PasswordMessage)
	if !ok || subtle.ConstantTimeCompare(
		[]byte(password.Password), []byte(s.config.Token)) != 1 {
		s.writeStartupError(backend, "28P01", "invalid username or password")
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	session := s.registerSession()
	defer s.unregisterSession(session)
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "16.0"})
	backend.Send(&pgproto3.ParameterStatus{Name: "server_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	backend.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	backend.Send(&pgproto3.ParameterStatus{Name: "integer_datetimes", Value: "on"})
	backend.Send(&pgproto3.BackendKeyData{ProcessID: sessionProcessID(session), SecretKey: session.secret})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := backend.Flush(); err != nil {
		return
	}

	state := &connectionState{
		backend:    backend,
		statements: make(map[string]preparedStatement),
		portals:    make(map[string]preparedPortal),
	}
	for {
		message, err := backend.Receive()
		if err != nil {
			return
		}
		switch message := message.(type) {
		case *pgproto3.Query:
			s.handleSimpleQuery(session, state, message.String)
		case *pgproto3.Parse:
			parameterOIDs := append([]uint32(nil), message.ParameterOIDs...)
			parameterOIDs = appendMissingParameterOIDs(parameterOIDs, message.Query)
			state.statements[message.Name] = preparedStatement{
				SQL:           message.Query,
				ParameterOIDs: parameterOIDs,
			}
			backend.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Bind:
			if err := state.bind(message); err != nil {
				backend.Send(protocolError(err))
			} else {
				backend.Send(&pgproto3.BindComplete{})
			}
		case *pgproto3.Describe:
			if err := s.describe(session, state, message); err != nil {
				backend.Send(protocolError(err))
			}
		case *pgproto3.Execute:
			if err := s.execute(session, state, message); err != nil {
				backend.Send(protocolError(err))
			}
		case *pgproto3.Close:
			switch message.ObjectType {
			case 'S':
				delete(state.statements, message.Name)
			case 'P':
				delete(state.portals, message.Name)
			default:
				backend.Send(protocolError(fmt.Errorf("unsupported close target %q", message.ObjectType)))
				continue
			}
			backend.Send(&pgproto3.CloseComplete{})
		case *pgproto3.Flush:
			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Sync:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if err := backend.Flush(); err != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		default:
			backend.Send(protocolError(fmt.Errorf("unsupported frontend message %T", message)))
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			_ = backend.Flush()
		}
	}
}

func appendMissingParameterOIDs(oids []uint32, sql string) []uint32 {
	maximum := len(oids)
	for _, match := range parameterMarker.FindAllStringSubmatch(sql, -1) {
		position, err := strconv.Atoi(match[1])
		if err == nil && position > maximum {
			maximum = position
		}
	}
	for len(oids) < maximum {
		oids = append(oids, 0)
	}
	return oids
}

func (s *Server) writeStartupError(backend *pgproto3.Backend, code, message string) {
	backend.Send(&pgproto3.ErrorResponse{
		Severity:            "FATAL",
		SeverityUnlocalized: "FATAL",
		Code:                code,
		Message:             message,
	})
	_ = backend.Flush()
}

func (s *Server) registerSession() *session {
	secretBytes := make([]byte, 4)
	_, _ = rand.Read(secretBytes)
	secret := binary.BigEndian.Uint32(secretBytes)

	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		s.processID++
		if s.processID == 0 {
			s.processID++
		}
		if _, exists := s.active[s.processID]; !exists {
			break
		}
	}
	session := &session{server: s, secret: secret}
	s.active[s.processID] = session
	// Store the process ID on the session via a side map entry for BackendKeyData.
	session.cancel = nil
	return session
}

func sessionProcessID(value *session) uint32 {
	value.server.mu.Lock()
	defer value.server.mu.Unlock()
	for processID, active := range value.server.active {
		if active == value {
			return processID
		}
	}
	return 0
}

func (s *Server) unregisterSession(active *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for processID, candidate := range s.active {
		if candidate == active {
			delete(s.active, processID)
			return
		}
	}
}

func (s *Server) cancel(processID, secret uint32) {
	s.mu.Lock()
	active := s.active[processID]
	if active == nil || subtle.ConstantTimeCompare(
		[]byte(strconv.FormatUint(uint64(active.secret), 10)),
		[]byte(strconv.FormatUint(uint64(secret), 10)),
	) != 1 {
		s.mu.Unlock()
		return
	}
	cancel := active.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) handleSimpleQuery(active *session, state *connectionState, sql string) {
	if strings.TrimSpace(sql) == "" {
		state.backend.Send(&pgproto3.EmptyQueryResponse{})
		state.backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		_ = state.backend.Flush()
		return
	}
	result, err := s.executeRequest(active, sql, nil)
	if err != nil {
		state.backend.Send(err)
		state.backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		_ = state.backend.Flush()
		return
	}
	sendResult(state.backend, result, nil)
	state.backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	_ = state.backend.Flush()
}

func (state *connectionState) bind(message *pgproto3.Bind) error {
	statement, ok := state.statements[message.PreparedStatement]
	if !ok {
		return fmt.Errorf("prepared statement %q does not exist", message.PreparedStatement)
	}
	parameters := make([]any, len(message.Parameters))
	for i, raw := range message.Parameters {
		format := int16(0)
		switch len(message.ParameterFormatCodes) {
		case 0:
		case 1:
			format = message.ParameterFormatCodes[0]
		default:
			if i < len(message.ParameterFormatCodes) {
				format = message.ParameterFormatCodes[i]
			} else {
				return fmt.Errorf("parameter format code count is invalid")
			}
		}
		var oid uint32
		if i < len(statement.ParameterOIDs) {
			oid = statement.ParameterOIDs[i]
		}
		value, err := decodeParameter(raw, format, oid)
		if err != nil {
			return err
		}
		parameters[i] = value
	}
	state.portals[message.DestinationPortal] = preparedPortal{
		statement:         statement,
		parameters:        parameters,
		resultFormatCodes: append([]int16(nil), message.ResultFormatCodes...),
	}
	return nil
}

func (s *Server) describe(
	active *session,
	state *connectionState,
	message *pgproto3.Describe,
) error {
	switch message.ObjectType {
	case 'S':
		statement, ok := state.statements[message.Name]
		if !ok {
			return fmt.Errorf("prepared statement %q does not exist", message.Name)
		}
		state.backend.Send(&pgproto3.ParameterDescription{
			ParameterOIDs: statement.ParameterOIDs,
		})
		state.backend.Send(&pgproto3.NoData{})
	case 'P':
		portal, ok := state.portals[message.Name]
		if !ok {
			return fmt.Errorf("portal %q does not exist", message.Name)
		}
		result, err := s.executeRequest(active, portal.statement.SQL, portal.parameters)
		if err != nil {
			return &pgError{response: err}
		}
		portal.result = result
		portal.rowOffset = 0
		portal.described = true
		state.portals[message.Name] = portal
		description := rowDescription(*result, portal.resultFormatCodes)
		if len(description.Fields) == 0 {
			state.backend.Send(&pgproto3.NoData{})
		} else {
			state.backend.Send(description)
		}
	default:
		return fmt.Errorf("unsupported describe target %q", message.ObjectType)
	}
	return nil
}

func (s *Server) execute(
	active *session,
	state *connectionState,
	message *pgproto3.Execute,
) error {
	portal, ok := state.portals[message.Portal]
	if !ok {
		return fmt.Errorf("portal %q does not exist", message.Portal)
	}
	var result *query.Result
	if portal.result != nil {
		result = portal.result
	} else {
		executed, err := s.executeRequest(active, portal.statement.SQL, portal.parameters)
		if err != nil {
			return &pgError{response: err}
		}
		result = executed
	}
	portal.result = result
	sendRowBatch(state.backend, &portal, message.MaxRows)
	state.portals[message.Portal] = portal
	return nil
}

type pgError struct {
	response *pgproto3.ErrorResponse
}

func (e *pgError) Error() string {
	return e.response.Message
}

func (s *Server) executeRequest(
	active *session,
	sql string,
	parameters []any,
) (*query.Result, *pgproto3.ErrorResponse) {
	payload, err := json.Marshal(query.Request{SQL: sql, Parameters: parameters})
	if err != nil {
		return nil, protocolError(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	active.cancel = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		active.cancel = nil
		s.mu.Unlock()
	}()

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"http://duckdb-runtime/api/v1/query",
		bytes.NewReader(payload),
	)
	if err != nil {
		return nil, protocolError(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+s.config.Token)
	recorder := httptest.NewRecorder()
	s.config.Handler.ServeHTTP(recorder, request)
	if ctx.Err() != nil {
		return nil, &pgproto3.ErrorResponse{
			Severity:            "ERROR",
			SeverityUnlocalized: "ERROR",
			Code:                "57014",
			Message:             "query canceled",
		}
	}
	if recorder.Code >= 200 && recorder.Code < 300 {
		decoder := json.NewDecoder(recorder.Body)
		decoder.UseNumber()
		var result query.Result
		if err := decoder.Decode(&result); err != nil {
			return nil, protocolError(err)
		}
		return &result, nil
	}
	var response struct {
		QueryID string `json:"queryId"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		return nil, protocolError(fmt.Errorf("decode query error: %w", err))
	}
	return nil, &pgproto3.ErrorResponse{
		Severity:            "ERROR",
		SeverityUnlocalized: "ERROR",
		Code:                mapSQLState(recorder.Code, response.Error.Code),
		Message:             response.Error.Message,
		Detail:              response.QueryID,
	}
}

func sendResult(
	backend *pgproto3.Backend,
	result *query.Result,
	formatCodes []int16,
) {
	description := rowDescription(*result, formatCodes)
	if len(description.Fields) > 0 {
		backend.Send(description)
		for _, row := range result.Rows {
			values := make([][]byte, len(result.Columns))
			for i, column := range result.Columns {
				format := formatCode(formatCodes, i)
				values[i] = encodeValue(row[column], format, description.Fields[i].DataTypeOID)
			}
			backend.Send(&pgproto3.DataRow{Values: values})
		}
	}
	tag := commandTag(*result)
	backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
}

func sendRowBatch(
	backend *pgproto3.Backend,
	portal *preparedPortal,
	maxRows uint32,
) {
	description := rowDescription(*portal.result, portal.resultFormatCodes)
	if !portal.described {
		portal.described = true
		if len(description.Fields) == 0 {
			backend.Send(&pgproto3.NoData{})
		} else {
			backend.Send(description)
		}
	}
	end := len(portal.result.Rows)
	suspended := false
	if maxRows > 0 && portal.rowOffset+int(maxRows) < end {
		end = portal.rowOffset + int(maxRows)
		suspended = true
	}
	for _, row := range portal.result.Rows[portal.rowOffset:end] {
		values := make([][]byte, len(portal.result.Columns))
		for i, column := range portal.result.Columns {
			format := formatCode(portal.resultFormatCodes, i)
			values[i] = encodeValue(
				row[column],
				format,
				description.Fields[i].DataTypeOID,
			)
		}
		backend.Send(&pgproto3.DataRow{Values: values})
	}
	portal.rowOffset = end
	if suspended {
		backend.Send(&pgproto3.PortalSuspended{})
		return
	}
	backend.Send(&pgproto3.CommandComplete{
		CommandTag: []byte(commandTag(*portal.result)),
	})
	portal.result = nil
	portal.rowOffset = 0
}

func commandTag(result query.Result) string {
	if len(result.Columns) > 0 {
		return "SELECT " + strconv.Itoa(len(result.Rows))
	}
	if result.RowsAffected > 0 {
		return "UPDATE " + strconv.FormatInt(result.RowsAffected, 10)
	}
	return "OK"
}

func rowDescription(result query.Result, formatCodes []int16) *pgproto3.RowDescription {
	description := &pgproto3.RowDescription{
		Fields: make([]pgproto3.FieldDescription, len(result.Columns)),
	}
	for i, column := range result.Columns {
		oid, size := inferOID(result.Rows, column)
		description.Fields[i] = pgproto3.FieldDescription{
			Name:         []byte(column),
			DataTypeOID:  oid,
			DataTypeSize: size,
			TypeModifier: -1,
			Format:       formatCode(formatCodes, i),
		}
	}
	return description
}

func inferOID(rows []map[string]any, column string) (uint32, int16) {
	for _, row := range rows {
		value := row[column]
		if tagged, ok := value.(map[string]any); ok && tagged["$duckdbType"] == "number" {
			number, _ := tagged["value"].(string)
			if strings.ContainsAny(number, ".eE") {
				return 1700, -1
			}
			return 20, 8
		}
		switch value.(type) {
		case bool:
			return 16, 1
		case json.Number:
			return 20, 8
		case float32, float64:
			return 701, 8
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
			return 20, 8
		case []byte:
			return 17, -1
		case nil:
			continue
		default:
			return 25, -1
		}
	}
	return 25, -1
}

func decodeParameter(value []byte, format int16, oid uint32) (any, error) {
	if value == nil {
		return nil, nil
	}
	if format == 0 {
		switch oid {
		case 16:
			return string(value) == "t" || string(value) == "true", nil
		case 20, 21, 23, 26:
			return strconv.ParseInt(string(value), 10, 64)
		case 700, 701:
			return strconv.ParseFloat(string(value), 64)
		default:
			return string(value), nil
		}
	}
	switch oid {
	case 16:
		return len(value) > 0 && value[0] != 0, nil
	case 21:
		if len(value) != 2 {
			return nil, fmt.Errorf("invalid int2 parameter")
		}
		return int64(int16(binary.BigEndian.Uint16(value))), nil
	case 23:
		if len(value) != 4 {
			return nil, fmt.Errorf("invalid int4 parameter")
		}
		return int64(int32(binary.BigEndian.Uint32(value))), nil
	case 20:
		if len(value) != 8 {
			return nil, fmt.Errorf("invalid int8 parameter")
		}
		return int64(binary.BigEndian.Uint64(value)), nil
	case 700:
		if len(value) != 4 {
			return nil, fmt.Errorf("invalid float4 parameter")
		}
		return math.Float32frombits(binary.BigEndian.Uint32(value)), nil
	case 701:
		if len(value) != 8 {
			return nil, fmt.Errorf("invalid float8 parameter")
		}
		return math.Float64frombits(binary.BigEndian.Uint64(value)), nil
	case 17:
		return append([]byte(nil), value...), nil
	default:
		return nil, fmt.Errorf("binary parameter type OID %d is unsupported", oid)
	}
}

func encodeValue(value any, format int16, oid uint32) []byte {
	if value == nil {
		return nil
	}
	if tagged, ok := value.(map[string]any); ok {
		if _, exists := tagged["$duckdbType"]; exists {
			value = tagged["value"]
		}
	}
	if format == 0 {
		switch typed := value.(type) {
		case bool:
			if typed {
				return []byte("t")
			}
			return []byte("f")
		case []byte:
			return typed
		case string:
			return []byte(typed)
		case json.Number:
			return []byte(typed.String())
		case float32:
			return []byte(strconv.FormatFloat(float64(typed), 'g', -1, 32))
		case float64:
			return []byte(strconv.FormatFloat(typed, 'g', -1, 64))
		default:
			encoded, err := json.Marshal(value)
			if err == nil {
				return encoded
			}
			return []byte(fmt.Sprint(value))
		}
	}
	switch oid {
	case 16:
		if value == true {
			return []byte{1}
		}
		return []byte{0}
	case 20, 21, 23:
		number, err := strconv.ParseInt(fmt.Sprint(value), 10, 64)
		if err != nil {
			return []byte(fmt.Sprint(value))
		}
		switch oid {
		case 21:
			out := make([]byte, 2)
			binary.BigEndian.PutUint16(out, uint16(int16(number)))
			return out
		case 23:
			out := make([]byte, 4)
			binary.BigEndian.PutUint32(out, uint32(int32(number)))
			return out
		default:
			out := make([]byte, 8)
			binary.BigEndian.PutUint64(out, uint64(number))
			return out
		}
	case 701:
		number, err := strconv.ParseFloat(fmt.Sprint(value), 64)
		if err != nil {
			return []byte(fmt.Sprint(value))
		}
		out := make([]byte, 8)
		binary.BigEndian.PutUint64(out, math.Float64bits(number))
		return out
	default:
		return []byte(fmt.Sprint(value))
	}
}

func formatCode(codes []int16, index int) int16 {
	switch len(codes) {
	case 0:
		return 0
	case 1:
		return codes[0]
	default:
		if index < len(codes) {
			return codes[index]
		}
		return 0
	}
}

func protocolError(err error) *pgproto3.ErrorResponse {
	var pgErr *pgError
	if errors.As(err, &pgErr) {
		return pgErr.response
	}
	return &pgproto3.ErrorResponse{
		Severity:            "ERROR",
		SeverityUnlocalized: "ERROR",
		Code:                "XX000",
		Message:             err.Error(),
	}
}

func mapSQLState(status int, code string) string {
	switch {
	case status == http.StatusUnauthorized:
		return "28P01"
	case status == http.StatusTooManyRequests:
		return "57014"
	case status == http.StatusGatewayTimeout:
		return "57014"
	case code == "invalid_request":
		return "22000"
	case code == "query_id_conflict":
		return "55P03"
	default:
		return "XX000"
	}
}
