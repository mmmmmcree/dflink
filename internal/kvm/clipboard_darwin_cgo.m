//go:build darwin && cgo

#import <AppKit/AppKit.h>
#import <Foundation/Foundation.h>
#include <stdlib.h>
#include <string.h>

long long dflinkMacPasteboardChangeCount(void) {
    @autoreleasepool {
        return (long long)[[NSPasteboard generalPasteboard] changeCount];
    }
}

char *dflinkMacPasteboardReadText(void) {
    @autoreleasepool {
        NSString *s = [[NSPasteboard generalPasteboard] stringForType:NSPasteboardTypeString];
        if (!s) {
            return NULL;
        }
        const char *utf8 = [s UTF8String];
        if (!utf8) {
            return NULL;
        }
        return strdup(utf8);
    }
}

int dflinkMacPasteboardWriteText(const char *text) {
    @autoreleasepool {
        NSString *s = [NSString stringWithUTF8String:(text ? text : "")];
        if (!s) {
            return -1;
        }
        NSPasteboard *pb = [NSPasteboard generalPasteboard];
        [pb clearContents];
        return [pb setString:s forType:NSPasteboardTypeString] ? 0 : -1;
    }
}

char *dflinkMacPasteboardReadFilesJSON(void) {
    @autoreleasepool {
        NSPasteboard *pb = [NSPasteboard generalPasteboard];
        NSArray<NSPasteboardItem *> *items = [pb pasteboardItems];
        NSMutableArray<NSString *> *paths = [NSMutableArray array];
        if (items) {
            for (NSPasteboardItem *item in items) {
                NSString *urlStr = [item stringForType:NSPasteboardTypeFileURL];
                if (!urlStr) {
                    continue;
                }
                NSURL *u = [NSURL URLWithString:urlStr];
                NSURL *fp = u ? [u filePathURL] : nil;
                if (fp && [fp path]) {
                    [paths addObject:[fp path]];
                }
            }
        }
        NSError *err = nil;
        NSData *data = [NSJSONSerialization dataWithJSONObject:paths options:0 error:&err];
        if (!data || err) {
            return NULL;
        }
        NSString *json = [[NSString alloc] initWithData:data encoding:NSUTF8StringEncoding];
        if (!json) {
            return NULL;
        }
        const char *utf8 = [json UTF8String];
        return utf8 ? strdup(utf8) : NULL;
    }
}

int dflinkMacPasteboardWriteFilesJSON(const char *jsonStr) {
    @autoreleasepool {
        if (!jsonStr) {
            return -1;
        }
        NSData *data = [NSData dataWithBytes:jsonStr length:strlen(jsonStr)];
        NSError *err = nil;
        id obj = [NSJSONSerialization JSONObjectWithData:data options:0 error:&err];
        if (!obj || err || ![obj isKindOfClass:[NSArray class]]) {
            return -1;
        }
        NSMutableArray<NSURL *> *urls = [NSMutableArray array];
        for (id item in (NSArray *)obj) {
            if ([item isKindOfClass:[NSString class]] && [(NSString *)item length] > 0) {
                NSURL *u = [NSURL fileURLWithPath:(NSString *)item];
                if (u) {
                    [urls addObject:u];
                }
            }
        }
        if ([urls count] == 0) {
            return -1;
        }
        NSPasteboard *pb = [NSPasteboard generalPasteboard];
        [pb clearContents];
        return [pb writeObjects:urls] ? 0 : -1;
    }
}

int dflinkMacIsFrontmostVSCode(void) {
    @autoreleasepool {
        NSRunningApplication *app = [[NSWorkspace sharedWorkspace] frontmostApplication];
        if (!app) {
            return 0;
        }
        NSString *bid = [app bundleIdentifier];
        if (!bid) {
            return 0;
        }
        if ([bid isEqualToString:@"com.microsoft.VSCode"] ||
            [bid isEqualToString:@"com.microsoft.VSCodeInsiders"]) {
            return 1;
        }
        return 0;
    }
}
