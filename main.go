package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;

static void store_host_api(const cliproxy_host_api* host) {
	stored_host = host;
}

static void clear_host_api(void) {
	stored_host = NULL;
}

static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (stored_host == NULL || stored_host->call == NULL) {
		return 1;
	}
	return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}

static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) {
		stored_host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"strings"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/thelazylancer/cpa-qwenwork/internal/qwenwork"
)

var version = "0.3.4"

var svc = qwenwork.NewService(callHost, version)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || plugin == nil || uint32(host.abi_version) != pluginabi.ABIVersion {
		return 1
	}
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, reqPtr *C.uint8_t, reqLen C.size_t, resp *C.cliproxy_buffer) C.int {
	if method == nil || resp == nil {
		return 1
	}
	var payload []byte
	if reqPtr != nil && reqLen > 0 {
		payload = C.GoBytes(unsafe.Pointer(reqPtr), C.int(reqLen))
	}
	out, failed := svc.HandleMethod(C.GoString(method), payload)
	if len(out) > 0 {
		buf := C.malloc(C.size_t(len(out)))
		if buf == nil {
			return 1
		}
		copy(unsafe.Slice((*byte)(buf), len(out)), out)
		resp.ptr = buf
		resp.len = C.size_t(len(out))
	}
	if failed {
		return 1
	}
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	svc.Shutdown()
	C.clear_host_api()
}

func callHost(method string, payload any) (json.RawMessage, error) {
	reqBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))

	var reqPtr *C.uint8_t
	if len(reqBytes) > 0 {
		reqPtr = (*C.uint8_t)(unsafe.Pointer(&reqBytes[0]))
	}
	var respBuf C.cliproxy_buffer
	rc := C.call_host_api(cMethod, reqPtr, C.size_t(len(reqBytes)), &respBuf)
	var respBytes []byte
	if respBuf.ptr != nil && respBuf.len > 0 {
		respBytes = C.GoBytes(respBuf.ptr, C.int(respBuf.len))
		C.free_host_buffer(respBuf.ptr, respBuf.len)
	}
	if rc != 0 && len(respBytes) == 0 {
		return nil, fmt.Errorf("host call %s failed with status %d", method, int(rc))
	}
	var env pluginabi.Envelope
	if err := json.Unmarshal(respBytes, &env); err != nil {
		if rc != 0 {
			return nil, fmt.Errorf("host call %s failed: %s", method, strings.TrimSpace(string(respBytes)))
		}
		return json.RawMessage(respBytes), nil
	}
	if !env.OK {
		if env.Error != nil {
			return nil, env.Error
		}
		return nil, fmt.Errorf("host call %s returned error", method)
	}
	return env.Result, nil
}
