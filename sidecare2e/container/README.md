commit cc98b74a7a930d619efe2a73caef111818965083
Author: Bitprecipice <bitprecipice@proton.me>
Date:   Tue Dec 22 10:08:56 2026 -0600

    Name the page's test build by its folder (SITE-3)

diff --git a/sidecare2e/user_site_page_test.go b/sidecare2e/user_site_page_test.go
index 221306689..796d1dbd4 100644
--- a/sidecare2e/user_site_page_test.go
+++ b/sidecare2e/user_site_page_test.go
@@ -57,7 +57,7 @@ type sitePageSettings struct {
 	Address string
 	// A folder with the key origin's four files to serve in place of the ones staged here, such as a promotion's.
 	KeyOrigin string
-	// The script the page's local model answers by, in the build that asks the test for it (testdata/page/build), and the
+	// The script the page's local model answers by, in the build that asks the test for it (testdata/page/testbuild), and the
 	// authorities that build trusts beyond the exits. Nil opens the page as a release builds it.
 	Model *computetest.ScriptedModel
 	Roots []byte
