#include <stdio.h>
#include <stdlib.h>

#include <cert.h>
#include <nss.h>
#include <pk11pub.h>
#include <prerror.h>

static void require(int success, const char *step) {
    if (!success) {
        fprintf(stderr, "Chromium trust setup failed at %s (%d)\n", step, PR_GetError());
        exit(1);
    }
}

static void trust_root(PK11SlotInfo *slot, const char *pem, const char *nickname) {
    char certificate[8192];
    FILE *file = fopen(pem, "rb");
    require(file != NULL, "open fixture CA");
    size_t size = fread(certificate, 1, sizeof certificate, file);
    require(!ferror(file) && feof(file) && size > 0, "read fixture CA");
    fclose(file);

    CERTCertificate *root = CERT_DecodeCertFromPackage(certificate, (int)size);
    require(root != NULL, "decode fixture CA");
    CERTCertTrust trust;
    require(CERT_DecodeTrustString(&trust, "C,,") == SECSuccess, "configure HTTPS CA trust");
    require(PK11_ImportCert(slot, root, CK_INVALID_HANDLE, nickname, PR_FALSE) == SECSuccess, "import fixture CA");
    require(CERT_ChangeCertTrust(CERT_GetDefaultCertDB(), root, &trust) == SECSuccess, "trust fixture CA");
    CERT_DestroyCertificate(root);
}

int main(int argc, char **argv) {
    if (argc != 4) {
        fprintf(stderr, "usage: trust-chromium-roots sql:profile-db issuer.pem pebble.pem\n");
        return 2;
    }
    require(NSS_InitReadWrite(argv[1]) == SECSuccess, "open the private NSS database");
    PK11SlotInfo *slot = PK11_GetInternalKeySlot();
    require(slot != NULL, "open the private NSS token");
    if (PK11_NeedUserInit(slot)) {
        require(PK11_InitPin(slot, NULL, NULL) == SECSuccess, "initialize the private NSS token");
    }
    trust_root(slot, argv[2], "WEB1 fixture issuer");
    trust_root(slot, argv[3], "WEB1 Pebble CA");
    PK11_FreeSlot(slot);
    require(NSS_Shutdown() == SECSuccess, "close the private NSS database");
    return 0;
}
