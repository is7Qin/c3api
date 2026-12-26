// SPDX-License-Identifier: AGPL-3.0-or-later
package continuation

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/hkdf"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	HKDFLabel   = "c3api/routing/continuation/v1"
	RedisPrefix = "c3api:cont:"
	TTL         = 24 * time.Hour
	ttlSeconds  = int(TTL / time.Second)
)

type Binding struct {
	AccountID   int64
	Fingerprint domain.CandidateFingerprintVal
	// IdentityRevision 是**身份代际 K**（identity_revision），不是客户端 CAS
	// 令牌 C（lifecycle_revision）。绑定按 (I=指纹, K) 围栏在途续跑；
	// C 只围栏管理员写入，与绑定身份无关。
	IdentityRevision int64
	RedisAcked       bool
	// Files 按完整 JSON 签名并逐字节撤销；零值必须保持旧记录原样。
	Egress domain.EgressPin `json:",omitzero"`
}

type redisWire struct {
	AccountID        string `json:"account_id"`
	Fingerprint      string `json:"fingerprint"`
	IdentityRevision string `json:"identity_revision"`
	RedisAcked       bool   `json:"redis_acked"`
	ProxyID          string `json:"proxy_id,omitempty"`
	EgressKey        string `json:"egress_key,omitempty"`
}

func encodeWire(b Binding) []byte {
	w := redisWire{
		AccountID:        strconv.FormatInt(b.AccountID, 10),
		Fingerprint:      domain.CandidateFPHex(b.Fingerprint),
		IdentityRevision: strconv.FormatInt(b.IdentityRevision, 10),
		RedisAcked:       true,
	}
	if b.Egress != (domain.EgressPin{}) {
		w.ProxyID = strconv.FormatInt(b.Egress.ProxyID, 10)
		w.EgressKey = hex.EncodeToString(b.Egress.Key[:])
	}
	data, _ := json.Marshal(w)
	return data
}

func parseBinding(data []byte) (Binding, bool) {
	var w redisWire
	if json.Unmarshal(data, &w) != nil || !w.RedisAcked {
		return Binding{}, false
	}
	b := Binding{RedisAcked: true}
	var err error
	b.AccountID, err = strconv.ParseInt(w.AccountID, 10, 64)
	if err != nil {
		return Binding{}, false
	}
	b.IdentityRevision, err = strconv.ParseInt(w.IdentityRevision, 10, 64)
	if err != nil {
		return Binding{}, false
	}
	b.Fingerprint, err = domain.HexToID(w.Fingerprint)
	if err != nil {
		return Binding{}, false
	}
	if w.ProxyID != "" || w.EgressKey != "" {
		b.Egress.ProxyID, err = strconv.ParseInt(w.ProxyID, 10, 64)
		if err != nil || len(w.EgressKey) != 2*len(b.Egress.Key) {
			return Binding{}, false
		}
		key, err := hex.DecodeString(w.EgressKey)
		if err != nil {
			return Binding{}, false
		}
		copy(b.Egress.Key[:], key)
	}
	// CAS 比较原始字节。只接受规范四键或六键；重复、额外、显式空值和非规范数字/hex 均不等。
	if b.validate() != nil || !bytes.Equal(encodeWire(b), data) {
		return Binding{}, false
	}
	return b, true
}

func deriveHMACKey(authSecret string) ([]byte, error) {
	if authSecret == "" {
		return nil, fmt.Errorf("continuation: empty auth secret")
	}
	r := hkdf.New(sha256.New, []byte(authSecret), nil, []byte(HKDFLabel))
	key := make([]byte, 32)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

func encodeUvarint(n uint64) []byte {
	var buf [10]byte
	l := binary.PutUvarint(buf[:], n)
	return buf[:l]
}

func canonicalTuple(userID, groupID int64, routeClassID domain.RouteClassIDVal, protocolTag, continuationID string) []byte {
	var out []byte
	out = append(out, 1)
	for _, f := range [][]byte{
		func() []byte { var b [8]byte; binary.BigEndian.PutUint64(b[:], uint64(userID)); return b[:] }(),
		func() []byte { var b [8]byte; binary.BigEndian.PutUint64(b[:], uint64(groupID)); return b[:] }(),
		routeClassID[:],
		[]byte(protocolTag),
		[]byte(continuationID),
	} {
		out = append(out, encodeUvarint(uint64(len(f)))...)
		out = append(out, f...)
	}
	return out
}

func hmacTruncate128(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(data)
	sum := m.Sum(nil)
	return sum[:16]
}

type Store struct {
	client  *redis.Client
	hmacKey []byte
	now     func() time.Time
}

func New(client *redis.Client, authSecret string) (*Store, error) {
	key, err := deriveHMACKey(authSecret)
	if err != nil {
		return nil, err
	}
	return &Store{client: client, hmacKey: key, now: time.Now}, nil
}

func (s *Store) RedisKey(userID, groupID int64, routeClassID domain.RouteClassIDVal, protocolTag, continuationID string) (string, error) {
	if continuationID == "" {
		return "", fmt.Errorf("continuation: empty continuation_id")
	}
	if protocolTag == "" {
		return "", fmt.Errorf("continuation: empty protocol tag")
	}
	data := canonicalTuple(userID, groupID, routeClassID, protocolTag, continuationID)
	trunc := hmacTruncate128(s.hmacKey, data)
	return RedisPrefix + hex.EncodeToString(trunc), nil
}

// luaCASSource 是绑定 CAS 脚本源：同步路径经 luaCAS（Script.Run：EVALSHA +
// NOSCRIPT 冷启回退）执行；批量路径把它作为**普通 EVAL** 排进 pipeline（不依赖
// Script.Run 排队期 fallback——pipeline 内 EVALSHA 的 NOSCRIPT 在 Exec 时才出现，
// 回退无法生效）。两条路径同源脚本、同 source 常量。
const luaCASSource = `
local v = redis.call('GET', KEYS[1])
if not v then
  redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
  return 'created'
end
if v == ARGV[1] then
  redis.call('EXPIRE', KEYS[1], ARGV[2])
  return 'refreshed'
else
  return 'conflict'
end
`

var luaCAS = redis.NewScript(luaCASSource)

var luaLookup = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v then
  return {nil, -2}
end
local ttl = redis.call('PTTL', KEYS[1])
return {v, ttl}
`)

// validate 校验续接和 Files 共用的路由身份；RedisAcked 由存储层写入、读时另验。
func (b Binding) validate() error {
	if b.AccountID <= 0 {
		return fmt.Errorf("continuation: invalid account_id %d", b.AccountID)
	}
	if b.IdentityRevision <= 0 {
		return fmt.Errorf("continuation: invalid identity revision %d", b.IdentityRevision)
	}
	if b.Fingerprint == (domain.CandidateFingerprintVal{}) {
		return fmt.Errorf("continuation: zero fingerprint")
	}
	if b.Egress != (domain.EgressPin{}) && (b.Egress.ProxyID <= 0 || b.Egress.Key == (domain.EgressResourceKey{})) {
		return fmt.Errorf("continuation: invalid egress pin")
	}
	return nil
}

func (s *Store) bindWire(req *BindRequest) (string, string, error) {
	b := Binding{AccountID: req.AccountID, Fingerprint: req.Fingerprint, IdentityRevision: req.IdentityRevision, Egress: req.Egress}
	if err := b.validate(); err != nil {
		return "", "", err
	}
	rkey, err := s.RedisKey(req.UserID, req.GroupID, req.RouteClassID, req.ProtocolTag, req.ContinuationID)
	if err != nil {
		return "", "", err
	}
	return rkey, string(encodeWire(b)), nil
}

func (s *Store) CreateOrRefresh(ctx context.Context, userID, groupID int64, routeClassID domain.RouteClassIDVal, protocolTag, continuationID string, accountID int64, fingerprint domain.CandidateFingerprintVal, identityRevision int64) (string, error) {
	return s.Bind(ctx, BindRequest{
		UserID: userID, GroupID: groupID, RouteClassID: routeClassID, ProtocolTag: protocolTag, ContinuationID: continuationID,
		AccountID: accountID, Fingerprint: fingerprint, IdentityRevision: identityRevision,
	})
}

// Bind 同步创建或刷新完全一致的绑定；同一续接键上的不同出口也算冲突。
func (s *Store) Bind(ctx context.Context, req BindRequest) (string, error) {
	rkey, payload, err := s.bindWire(&req)
	if err != nil {
		return "", err
	}
	res, err := luaCAS.Run(ctx, s.client, []string{rkey}, payload, strconv.Itoa(ttlSeconds)).Text()
	if err != nil {
		return "", err
	}
	switch res {
	case "created", "refreshed", "conflict":
		return res, nil
	default:
		return res, fmt.Errorf("continuation: unexpected lua result %q", res)
	}
}

// BindRequest 是同步与批量绑定共用的值快照；异步 worker 不持有 dispatch/请求 ctx/relay 切片。
type BindRequest struct {
	UserID           int64
	GroupID          int64
	RouteClassID     domain.RouteClassIDVal
	ProtocolTag      string
	ContinuationID   string
	AccountID        int64
	Fingerprint      domain.CandidateFingerprintVal
	IdentityRevision int64
	Egress           domain.EgressPin
}

// BindResult 是批量绑定的单条结果：Status ∈ {"created","refreshed","conflict"}；
// 该条在排队前的校验/编码错误（此时 Status 为空，Err 非 nil）逐条隔离，不阻断
// 其余条目。
type BindResult struct {
	Status string
	Err    error
}

// CreateOrRefreshBatch 与 CreateOrRefresh 同源校验/同源 key/payload，但把每个
// EVAL 排进同一 pipeline，**一次 Exec** 完成（一次 Redis 往返）。逐条结果区分
// created/refreshed/conflict 与逐条错误——逐条错误仅覆盖**排队前**的校验/key
// 生成失败（不写 Redis）。pipeline Exec 级错误 → 外层 error（整批失败）：go-redis
// 的 Pipeline.Exec 返回**任一命令**的首个错误（不限于连接/协议），故任一命令级
// 失败也使整批返回 error（返回 nil 切片）。
func (s *Store) CreateOrRefreshBatch(ctx context.Context, reqs []BindRequest) ([]BindResult, error) {
	results := make([]BindResult, len(reqs))
	if len(reqs) == 0 {
		return results, nil
	}
	pipe := s.client.Pipeline()
	cmds := make([]*redis.Cmd, len(reqs))
	queued := make([]bool, len(reqs))
	for i := range reqs {
		rkey, payload, err := s.bindWire(&reqs[i])
		if err != nil {
			results[i] = BindResult{Err: err}
			continue
		}
		cmds[i] = pipe.Eval(ctx, luaCASSource, []string{rkey}, payload, strconv.Itoa(ttlSeconds))
		queued[i] = true
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	for i := range reqs {
		if !queued[i] {
			continue
		}
		res, err := cmds[i].Text()
		if err != nil {
			results[i] = BindResult{Err: err}
			continue
		}
		switch res {
		case "created", "refreshed", "conflict":
			results[i] = BindResult{Status: res}
		default:
			results[i] = BindResult{Err: fmt.Errorf("continuation: unexpected lua result %q", res)}
		}
	}
	return results, nil
}

func (s *Store) Lookup(ctx context.Context, userID, groupID int64, routeClassID domain.RouteClassIDVal, protocolTag, continuationID string) (*Binding, bool, error) {
	rkey, err := s.RedisKey(userID, groupID, routeClassID, protocolTag, continuationID)
	if err != nil {
		return nil, false, err
	}
	start := s.now()
	raw, err := luaLookup.Run(ctx, s.client, []string{rkey}).Slice()
	completion := s.now()
	if err != nil {
		if err == redis.Nil {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(raw) != 2 {
		return nil, false, nil
	}
	if raw[0] == nil {
		return nil, false, nil
	}
	val, ok := raw[0].(string)
	if !ok {
		return nil, false, nil
	}
	var pttl int64
	switch v := raw[1].(type) {
	case int64:
		pttl = v
	case int:
		pttl = int64(v)
	default:
		return nil, false, nil
	}
	if pttl <= 0 {
		return nil, false, nil
	}
	// Freshness: the key must still be alive at command completion, measured
	// from the pre-command clock sample (no RTT extension).
	deadline := start.Add(time.Duration(pttl) * time.Millisecond)
	if !deadline.After(completion) {
		return nil, false, nil
	}
	b, valid := parseBinding([]byte(val))
	if !valid {
		return nil, false, nil
	}
	cp := b
	return &cp, true, nil
}
