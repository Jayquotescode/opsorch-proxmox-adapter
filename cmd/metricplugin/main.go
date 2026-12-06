// Command metricplugin exposes the Proxmox metric provider to OpsOrch Core
// over its stdio JSON-RPC plugin contract: one {"method","config","payload"}
// object per request on stdin, one {"result"} or {"error"} object per
// response on stdout.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/opsorch/opsorch-core/schema"

	"github.com/Jayquotescode/opsorch-proxmox-adapter/metric"
	"github.com/Jayquotescode/opsorch-proxmox-adapter/proxmox"
)

type rpcRequest struct {
	Method  string          `json:"method"`
	Config  map[string]any  `json:"config"`
	Payload json.RawMessage `json:"payload"`
}

type rpcResponse struct {
	Result any               `json:"result,omitempty"`
	Error  *proxmox.RPCError `json:"error,omitempty"`
}

var provider *metric.Provider

func main() {
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req rpcRequest
		if err := dec.Decode(&req); err != nil {
			if !errors.Is(err, io.EOF) {
				writeErr(enc, err)
			}
			return
		}
		prov, err := ensureProvider(req.Config)
		if err != nil {
			writeErr(enc, err)
			continue
		}
		ctx := context.Background()
		switch req.Method {
		case "metric.query":
			var q schema.MetricQuery
			if err := decode(req.Payload, &q); err != nil {
				writeErr(enc, err)
				continue
			}
			res, err := prov.Query(ctx, q)
			write(enc, res, err)
		case "metric.describe":
			var scope schema.QueryScope
			if err := decode(req.Payload, &scope); err != nil {
				writeErr(enc, err)
				continue
			}
			res, err := prov.Describe(ctx, scope)
			write(enc, res, err)
		default:
			writeErr(enc, fmt.Errorf("unknown method: %s", req.Method))
		}
	}
}

func decode(payload json.RawMessage, out any) error {
	if len(payload) == 0 || string(payload) == "null" {
		return nil
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}
	return nil
}

// ensureProvider builds the provider once from the first config it receives.
func ensureProvider(cfg map[string]any) (*metric.Provider, error) {
	if provider != nil {
		return provider, nil
	}
	p, err := metric.New(cfg)
	if err != nil {
		return nil, err
	}
	provider = p
	return provider, nil
}

func write(enc *json.Encoder, result any, err error) {
	if err != nil {
		writeErr(enc, err)
		return
	}
	_ = enc.Encode(rpcResponse{Result: result})
}

func writeErr(enc *json.Encoder, err error) {
	_ = enc.Encode(rpcResponse{Error: proxmox.ToRPCError(err)})
}
