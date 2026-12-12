//go:build darwin && cgo

package store

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <Security/Security.h>
#include <stdlib.h>

static CFMutableDictionaryRef fleet_kc_query(const char *service, const char *account) {
    CFStringRef cfService = CFStringCreateWithCString(kCFAllocatorDefault, service, kCFStringEncodingUTF8);
    CFStringRef cfAccount = CFStringCreateWithCString(kCFAllocatorDefault, account, kCFStringEncodingUTF8);
    if (!cfService || !cfAccount) {
        if (cfService) CFRelease(cfService);
        if (cfAccount) CFRelease(cfAccount);
        return NULL;
    }
    CFMutableDictionaryRef query = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    if (query) {
        CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword);
        CFDictionarySetValue(query, kSecAttrService, cfService);
        CFDictionarySetValue(query, kSecAttrAccount, cfAccount);
    }
    CFRelease(cfService);
    CFRelease(cfAccount);
    return query;
}

static OSStatus fleet_kc_set(const char *service, const char *account, const void *data, CFIndex len) {
    CFMutableDictionaryRef query = fleet_kc_query(service, account);
    if (!query) return errSecAllocate;

    CFDataRef cfData = CFDataCreate(kCFAllocatorDefault, (const UInt8 *)data, len);
    if (!cfData) {
        CFRelease(query);
        return errSecAllocate;
    }

    CFMutableDictionaryRef attrs = CFDictionaryCreateMutable(
        kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
    if (!attrs) {
        CFRelease(cfData);
        CFRelease(query);
        return errSecAllocate;
    }
    CFDictionarySetValue(attrs, kSecValueData, cfData);

    OSStatus status = SecItemUpdate(query, attrs);
    if (status == errSecItemNotFound) {
        CFDictionarySetValue(query, kSecValueData, cfData);
        status = SecItemAdd(query, NULL);
    }

    CFRelease(attrs);
    CFRelease(cfData);
    CFRelease(query);
    return status;
}

static OSStatus fleet_kc_get(const char *service, const char *account, void **outData, CFIndex *outLen) {
    *outData = NULL;
    *outLen = 0;

    CFMutableDictionaryRef query = fleet_kc_query(service, account);
    if (!query) return errSecAllocate;
    CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue);
    CFDictionarySetValue(query, kSecMatchLimit, kSecMatchLimitOne);

    CFTypeRef result = NULL;
    OSStatus status = SecItemCopyMatching(query, &result);
    CFRelease(query);

    if (status != errSecSuccess) {
        if (result) CFRelease(result);
        return status;
    }
    if (!result || CFGetTypeID(result) != CFDataGetTypeID()) {
        if (result) CFRelease(result);
        return errSecInternalError;
    }

    CFDataRef data = (CFDataRef)result;
    CFIndex len = CFDataGetLength(data);
    void *buf = malloc(len > 0 ? (size_t)len : 1);
    if (!buf) {
        CFRelease(result);
        return errSecAllocate;
    }
    if (len > 0) {
        CFDataGetBytes(data, CFRangeMake(0, len), (UInt8 *)buf);
    }
    CFRelease(result);

    *outData = buf;
    *outLen = len;
    return errSecSuccess;
}

static OSStatus fleet_kc_delete(const char *service, const char *account) {
    CFMutableDictionaryRef query = fleet_kc_query(service, account);
    if (!query) return errSecAllocate;
    OSStatus status = SecItemDelete(query);
    CFRelease(query);
    return status;
}
*/
import "C"

import (
	"fmt"
	"unsafe"

	"github.com/mbriggs/fleet/internal/fleet"
)

const keychainSupported = true

func keychainSet(service, account string, secret []byte) error {
	cService := C.CString(service)
	defer C.free(unsafe.Pointer(cService))
	cAccount := C.CString(account)
	defer C.free(unsafe.Pointer(cAccount))

	var dataPtr unsafe.Pointer
	if len(secret) > 0 {
		dataPtr = C.CBytes(secret)
		defer C.free(dataPtr)
	}
	status := C.fleet_kc_set(cService, cAccount, dataPtr, C.CFIndex(len(secret)))
	if status != C.errSecSuccess {
		return fleet.ConfigErr(fmt.Sprintf("macOS Keychain store failed for '%s': OSStatus %d", account, int(status)))
	}
	return nil
}

func keychainGet(service, account, logicalKey string) ([]byte, error) {
	cService := C.CString(service)
	defer C.free(unsafe.Pointer(cService))
	cAccount := C.CString(account)
	defer C.free(unsafe.Pointer(cAccount))

	var outPtr unsafe.Pointer
	var outLen C.CFIndex
	status := C.fleet_kc_get(cService, cAccount, &outPtr, &outLen)
	if status != C.errSecSuccess {
		return nil, fleet.NotFound("keychain secret", logicalKey)
	}
	defer C.free(outPtr)
	if outLen <= 0 {
		return []byte{}, nil
	}
	return C.GoBytes(outPtr, C.int(outLen)), nil
}

func keychainDelete(service, account string) {
	cService := C.CString(service)
	defer C.free(unsafe.Pointer(cService))
	cAccount := C.CString(account)
	defer C.free(unsafe.Pointer(cAccount))
	_ = C.fleet_kc_delete(cService, cAccount)
}
