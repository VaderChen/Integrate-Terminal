package sshutil

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kayrus/putty"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func SignerFromPPK(filePath string, passphrase string) (ssh.Signer, error) {
	puttyKey, err := putty.NewFromFile(filePath)
	if err != nil {
		return nil, err
	}

	// 先確認私鑰存在，避免套件將只有公鑰的檔案誤判為缺少密語。
	if len(puttyKey.PrivateKey) == 0 {
		return nil, errors.New("PPK 不含私鑰，請選擇完整的 PPK 私鑰檔案")
	}

	// 依檔案的加密標記決定是否使用密語；未加密時忽略已儲存的舊密語。
	var password []byte
	if puttyKey.Encryption != "none" {
		if passphrase == "" {
			return nil, fmt.Errorf("PPK 已加密（%s），請輸入此檔案的密語", puttyKey.Encryption)
		}
		password = []byte(passphrase)
	}
	rawKey, err := puttyKey.ParseRawPrivateKey(password)
	if err != nil {
		// 套件未提供可辨識的 HMAC 錯誤型別；僅轉換此驗證錯誤，其他錯誤保留。
		if strings.HasPrefix(err.Error(), "calculated HMAC ") {
			if puttyKey.Encryption == "none" {
				return nil, errors.New("PPK 完整性驗證失敗：此檔案未加密，請檢查檔案是否已變動或損毀")
			}
			return nil, errors.New("PPK 驗證失敗：密語不符或檔案損毀，請確認金鑰檔案與 PPK 密語")
		}
		return nil, err
	}

	return ssh.NewSignerFromKey(rawKey)
}

type HostTrustRequiredError struct {
	Host                 string   `json:"host"`
	Port                 int      `json:"port"`
	HostPattern          string   `json:"hostPattern"`
	KeyType              string   `json:"keyType"`
	FingerprintSHA256    string   `json:"fingerprintSHA256"`
	AuthorizedKey        string   `json:"authorizedKey"`
	PreviousFingerprints []string `json:"previousFingerprints,omitempty"`
}

func (e *HostTrustRequiredError) Error() string {
	payload, err := json.Marshal(e)
	if err != nil {
		return "HOST_TRUST_REQUIRED"
	}
	return "HOST_TRUST_REQUIRED:" + string(payload)
}

func KnownHostsCallback() (ssh.HostKeyCallback, error) {
	callback, err := loadKnownHosts()
	if err != nil {
		return nil, err
	}
	return requireTrustedHost(callback), nil
}

// loadKnownHosts 沒有任何 known_hosts 檔案時傳回 nil。
func loadKnownHosts() (ssh.HostKeyCallback, error) {
	paths, err := knownHostsFiles()
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	callback, err := knownhosts.New(paths...)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts: %w", err)
	}
	return callback, nil
}

// requireTrustedHost 將未知或不符的主機金鑰轉為可供使用者確認的提示。
func requireTrustedHost(callback ssh.HostKeyCallback) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if callback != nil {
			if err := callback(hostname, remote, key); err == nil {
				return nil
			} else {
				var keyErr *knownhosts.KeyError
				if errors.As(err, &keyErr) {
					host, port, hostPattern := resolveHostTrustTarget(hostname, remote.String())
					var previous []string
					for _, known := range keyErr.Want {
						previous = append(previous, ssh.FingerprintSHA256(known.Key))
					}
					return &HostTrustRequiredError{
						PreviousFingerprints: previous,
						Host:                 host,
						Port:                 port,
						HostPattern:          hostPattern,
						KeyType:              key.Type(),
						FingerprintSHA256:    ssh.FingerprintSHA256(key),
						AuthorizedKey:        strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
					}
				}
				return err
			}
		}

		host, port, hostPattern := resolveHostTrustTarget(hostname, remote.String())
		return &HostTrustRequiredError{
			Host:              host,
			Port:              port,
			HostPattern:       hostPattern,
			KeyType:           key.Type(),
			FingerprintSHA256: ssh.FingerprintSHA256(key),
			AuthorizedKey:     strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))),
		}
	}
}

// lookupAddr 與 lookupKey 只用來查詢已記錄的金鑰，永遠不會通過驗證。
type lookupAddr string

func (lookupAddr) Network() string  { return "tcp" }
func (a lookupAddr) String() string { return string(a) }

type lookupKey struct{}

func (lookupKey) Type() string    { return "" }
func (lookupKey) Marshal() []byte { return nil }
func (lookupKey) Verify([]byte, *ssh.Signature) error {
	return errors.New("lookup key cannot verify signatures")
}

// KnownHostKeyAlgorithms 依 known_hosts 傳回 address（host:port）的主機金鑰協商順序；
// 沒有紀錄時傳回 nil，沿用預設順序。
func KnownHostKeyAlgorithms(address string) []string {
	callback, err := loadKnownHosts()
	if err != nil {
		return nil
	}
	return preferKnownHostKeys(callback, address)
}

// preferKnownHostKeys 讓握手優先採用已信任的金鑰類型。伺服器常同時提供多種主機金鑰，
// 未指定順序時可能協商出另一種未記錄的金鑰，而被誤判為指紋不符。
// 其餘類型仍保留在後，伺服器真正更換金鑰時照常提示。
func preferKnownHostKeys(callback ssh.HostKeyCallback, address string) []string {
	var keyErr *knownhosts.KeyError
	if callback == nil || !errors.As(callback(address, lookupAddr(address), lookupKey{}), &keyErr) || len(keyErr.Want) == 0 {
		return nil
	}
	available := append(ssh.SupportedAlgorithms().HostKeys, ssh.InsecureAlgorithms().HostKeys...)
	var preferred, known, others []string
	for _, algorithm := range available {
		switch {
		case strings.Contains(algorithm, "-cert-"):
			// 維持憑證優先，不改變以 @cert-authority 信任主機的既有行為。
			preferred = append(preferred, algorithm)
		case slices.ContainsFunc(keyErr.Want, func(key knownhosts.KnownKey) bool {
			return key.Key.Type() == algorithm ||
				key.Key.Type() == ssh.KeyAlgoRSA && (algorithm == ssh.KeyAlgoRSASHA256 || algorithm == ssh.KeyAlgoRSASHA512)
		}):
			known = append(known, algorithm)
		default:
			others = append(others, algorithm)
		}
	}
	return slices.Concat(preferred, known, others)
}

func knownHostsFiles() ([]string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		return nil, fmt.Errorf("cannot resolve user home for known_hosts")
	}

	candidates := []string{
		filepath.Join(homeDir, ".ssh", "known_hosts"),
		filepath.Join(homeDir, ".ssh", "known_hosts2"),
	}

	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		info, statErr := os.Stat(candidate)
		if statErr == nil && !info.IsDir() {
			paths = append(paths, candidate)
		}
	}

	return paths, nil
}

func ApproveHost(hostPattern string, authorizedKey string) error {
	knownHostsWriteMu.Lock()
	defer knownHostsWriteMu.Unlock()

	homeDir, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(homeDir) == "" {
		return fmt.Errorf("cannot resolve user home for known_hosts")
	}

	sshDir := filepath.Join(homeDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return fmt.Errorf("create ssh dir: %w", err)
	}

	knownHostsPath := filepath.Join(sshDir, "known_hosts")
	if _, err := os.Stat(knownHostsPath); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(knownHostsPath, []byte{}, 0o600); err != nil {
			return fmt.Errorf("create known_hosts: %w", err)
		}
	}
	_ = os.Chmod(knownHostsPath, 0o600)

	publicKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil {
		return fmt.Errorf("parse host public key: %w", err)
	}

	line := knownhosts.Line([]string{hostPattern}, publicKey)
	existing, err := os.ReadFile(knownHostsPath)
	if err != nil {
		return fmt.Errorf("read known_hosts: %w", err)
	}
	if strings.Contains(string(existing), line) {
		return nil
	}

	file, err := os.OpenFile(knownHostsPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open known_hosts: %w", err)
	}
	defer file.Close()

	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		if _, err := file.WriteString("\n"); err != nil {
			return fmt.Errorf("append newline to known_hosts: %w", err)
		}
	}
	if _, err := file.WriteString(line + "\n"); err != nil {
		return fmt.Errorf("append host to known_hosts: %w", err)
	}
	return nil
}

func splitHostPort(address string) (string, int) {
	host, portValue, err := net.SplitHostPort(address)
	if err != nil {
		return address, 22
	}
	port, err := net.LookupPort("tcp", portValue)
	if err != nil {
		return host, 22
	}
	return host, port
}

func knownHostPattern(host string, port int) string {
	if port == 22 {
		return host
	}
	return fmt.Sprintf("[%s]:%d", host, port)
}

func resolveHostTrustTarget(hostname string, remoteAddress string) (string, int, string) {
	host, port := splitKnownHostsHostname(hostname)
	if host == "" {
		host, port = splitHostPort(remoteAddress)
	}
	return host, port, knownHostPattern(host, port)
}

func splitKnownHostsHostname(hostname string) (string, int) {
	if strings.HasPrefix(hostname, "[") {
		host, port := splitHostPort(hostname)
		return host, port
	}

	if strings.Count(hostname, ":") == 1 {
		host, port := splitHostPort(hostname)
		return host, port
	}

	return hostname, 22
}
