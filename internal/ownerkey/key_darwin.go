//go:build darwin && cgo

package ownerkey

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <string.h>
#include <stdlib.h>
static OSStatus ownerKey(const char *account, void *key, int create) {
 CFStringRef name = CFStringCreateWithCString(NULL,account,kCFStringEncodingUTF8);
 CFMutableDictionaryRef q=CFDictionaryCreateMutable(NULL,0,&kCFTypeDictionaryKeyCallBacks,&kCFTypeDictionaryValueCallBacks);
 CFDictionarySetValue(q,kSecClass,kSecClassGenericPassword);
 CFDictionarySetValue(q,kSecAttrService,CFSTR("org.ai-inference-mesh.wireguard.authority"));
 CFDictionarySetValue(q,kSecAttrAccount,name);
 CFRelease(name);
 OSStatus status;
 if(create==2){status=SecItemDelete(q);} else if(create){
  CFDataRef data=CFDataCreate(NULL,key,64);
  CFDictionarySetValue(q,kSecValueData,data);
  CFRelease(data);
  status=SecItemAdd(q,NULL);
 } else {
  CFDictionarySetValue(q,kSecReturnData,kCFBooleanTrue);
  CFTypeRef result=NULL;
  status=SecItemCopyMatching(q,&result);
  if(status==errSecSuccess){
   if(CFDataGetLength(result)!=64) status=errSecDecode;
   else memcpy(key,CFDataGetBytePtr(result),64);
   CFRelease(result);
  }
 }
 CFRelease(q);
 return status;
}
*/
import "C"
import (
	"crypto/ed25519"
	"fmt"
	"os"
	"unsafe"
)

const Available = true

func access(account string, k ed25519.PrivateKey, create bool) error {
	a := C.CString(account)
	defer C.free(unsafe.Pointer(a))
	var mode C.int
	if create {
		mode = 1
	}
	status := C.ownerKey(a, unsafe.Pointer(&k[0]), mode)
	if status == C.errSecItemNotFound {
		return os.ErrNotExist
	}
	if status != 0 {
		return fmt.Errorf("macOS Keychain denied WireGuard authority access (%d)", status)
	}
	return nil
}

func removeTestItem(account string) error {
	a := C.CString(account)
	defer C.free(unsafe.Pointer(a))
	if status := C.ownerKey(a, nil, 2); status != 0 {
		return fmt.Errorf("Keychain cleanup failed (%d)", status)
	}
	return nil
}
