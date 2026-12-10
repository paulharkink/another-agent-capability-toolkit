#import <Foundation/Foundation.h>
#import <LocalAuthentication/LocalAuthentication.h>

#include <stdio.h>
#include <unistd.h>

enum {
    approved = 0,
    denied = 10,
    failed = 11,
    unavailable = 12
};

int main(void) {
    @autoreleasepool {
        unsigned char header[2];
        if (fread(header, 1, sizeof(header), stdin) != sizeof(header)) {
            return unavailable;
        }
        size_t length = ((size_t)header[0] << 8) | header[1];
        char reason[4096];
        if (length == 0 || length > sizeof(reason) ||
            fread(reason, 1, length, stdin) != length) {
            return unavailable;
        }
        NSString *message = [[NSString alloc] initWithBytes:reason
                                                    length:length
                                                  encoding:NSUTF8StringEncoding];
        if (message == nil) {
            return unavailable;
        }

        LAContext *context = [[LAContext alloc] init];
        LAPolicy policy = LAPolicyDeviceOwnerAuthentication;
        if (![context canEvaluatePolicy:policy error:NULL]) {
            return unavailable;
        }

        // The parent keeps the pipe open until it withdraws the request or
        // exits. Invalidation retracts this specific authentication context.
        dispatch_async(dispatch_get_global_queue(QOS_CLASS_UTILITY, 0), ^{
            @autoreleasepool {
                (void)getc(stdin);
                [context invalidate];
            }
        });

        dispatch_semaphore_t complete = dispatch_semaphore_create(0);
        __block int outcome = unavailable;
        [context evaluatePolicy:policy
                 localizedReason:message
                           reply:^(BOOL success, NSError *error) {
            if (success) {
                outcome = approved;
            } else if ([error.domain isEqualToString:LAErrorDomain]) {
                switch (error.code) {
                    case LAErrorUserCancel:
                        outcome = denied;
                        break;
                    case LAErrorAuthenticationFailed:
                        outcome = failed;
                        break;
                    default:
                        break;
                }
            }
            dispatch_semaphore_signal(complete);
        }];
        dispatch_semaphore_wait(complete, DISPATCH_TIME_FOREVER);
        return outcome;
    }
}
