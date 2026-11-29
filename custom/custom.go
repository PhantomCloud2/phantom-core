package main

/*
#include "stdint.h"
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"unsafe"

	"internal-libcore/bridge"
	pb "internal-libcore/corerpc"
	v2 "internal-libcore/v2"
	"github.com/sagernet/sing-box/experimental/libbox"
	"github.com/sagernet/sing-box/log"
)

var emptyCStr = C.CString("")

//export setupOnce
func setupOnce(api unsafe.Pointer) {
	bridge.InitializeDartApi(api)
}

//export setup
func setup(baseDir, workingDir, tempDir *C.char, statusPort C.longlong, debug bool) (CErr *C.char) {
	err := v2.Setup(
		C.GoString(baseDir),
		C.GoString(workingDir),
		C.GoString(tempDir),
		int64(statusPort),
		debug,
	)

	return emptyOrErrorC(err)
}

//export start
func start(config *C.char, disableMemoryLimit bool) (CErr *C.char) {
	_, err := v2.Start(&pb.StartRequest{
		ConfigContent:          C.GoString(config),
		EnableOldCommandServer: true,
		DisableMemoryLimit:     disableMemoryLimit,
	})
	return emptyOrErrorC(err)
}

//export stop
func stop() (CErr *C.char) {
	_, err := v2.Stop()
	return emptyOrErrorC(err)
}

//export restart
func restart(config *C.char, disableMemoryLimit bool) (CErr *C.char) {
	_, err := v2.Restart(&pb.StartRequest{
		ConfigContent:          C.GoString(config),
		EnableOldCommandServer: true,
		DisableMemoryLimit:     disableMemoryLimit,
	})
	return emptyOrErrorC(err)
}

//export reload
func reload(config *C.char, disableMemoryLimit bool) (CErr *C.char) {
	_, err := v2.Reload(&pb.StartRequest{
		ConfigContent:          C.GoString(config),
		EnableOldCommandServer: true,
		DisableMemoryLimit:     disableMemoryLimit,
	})
	return emptyOrErrorC(err)
}

//export startCommandClient
func startCommandClient(command C.int, port C.longlong) *C.char {
	err := v2.StartCommand(int32(command), int64(port))
	return emptyOrErrorC(err)
}

//export stopCommandClient
func stopCommandClient(command C.int) *C.char {
	err := v2.StopCommand(int32(command))
	return emptyOrErrorC(err)
}

//export selectOutbound
func selectOutbound(groupTag, outboundTag *C.char) (CErr *C.char) {
	_, err := v2.SelectOutbound(&pb.SelectOutboundRequest{
		GroupTag:    C.GoString(groupTag),
		OutboundTag: C.GoString(outboundTag),
	})

	return emptyOrErrorC(err)
}

//export urlTest
func urlTest(groupTag *C.char) (CErr *C.char) {
	_, err := v2.URLTest(&pb.UrlTestRequest{
		GroupTag: C.GoString(groupTag),
	})

	return emptyOrErrorC(err)
}

// fetchSubscriptionWithECH fetches a URL using HTTP/3 and ECH for anti-censorship.
// It returns a JSON string with fields: status_code, headers, body.
// On error it returns "error:<message>".
//
// IMPORTANT: The Dart caller must free the returned C string via freeString()
// after calling toDartString() to avoid memory leaks or allocator mismatches
// across platforms (e.g. Windows MinGW CRT vs CoTaskMemFree).
//
//export fetchSubscriptionWithECH
func fetchSubscriptionWithECH(urlStr *C.char, headersJson *C.char, _ C.int) *C.char {
	client := libbox.NewCustomHTTPClient()
	request := client.NewRequest()
	if err := request.SetURL(C.GoString(urlStr)); err != nil {
		return C.CString("error:" + err.Error())
	}
	request.SetMethod("GET")

	// Parse and set headers
	var headers map[string]string
	if err := json.Unmarshal([]byte(C.GoString(headersJson)), &headers); err == nil {
		for k, v := range headers {
			request.SetHeader(k, v)
		}
	}

	resp, err := request.Execute()
	if err != nil {
		return C.CString("error:" + err.Error())
	}
	contentBox, err := resp.GetContent()
	if err != nil {
		return C.CString("error:" + err.Error())
	}
	return C.CString(contentBox.Value)
}

//export freeString
func freeString(ptr *C.char) {
	if ptr != nil && ptr != emptyCStr {
		C.free(unsafe.Pointer(ptr))
	}
}

func emptyOrErrorC(err error) *C.char {
	if err == nil {
		return emptyCStr
	}
	log.Error(err.Error())
	return C.CString(err.Error())
}

func main() {}
