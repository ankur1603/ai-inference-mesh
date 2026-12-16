package enrollment

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/url"
	"time"
)

type Authority struct {
	cert *x509.Certificate
	key  crypto.Signer
}

func NewAuthority(cert, key []byte) (Authority, error) {
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return Authority{}, err
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	k, ok := pair.PrivateKey.(crypto.Signer)
	if err != nil || !ok || !c.IsCA {
		return Authority{}, errors.New("enrollment requires a certificate-signing CA")
	}
	keyUsageOID := asn1.ObjectIdentifier{2, 5, 29, 15}
	for _, extension := range c.Extensions {
		if extension.Id.Equal(keyUsageOID) && c.KeyUsage&x509.KeyUsageCertSign == 0 {
			return Authority{}, errors.New("enrollment CA key usage excludes certificate signing")
		}
	}
	return Authority{c, k}, nil
}

func serial() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) }

func CreateAuthority(name string) (cert, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	number, err := serial()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(1, 0, 0), IsCA: true,
		BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		return nil, nil, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), nil
}

func (a Authority) issue(name, host string, key any, usage []x509.ExtKeyUsage, clusterID ...string) ([]byte, error) {
	now := time.Now()
	if now.Before(a.cert.NotBefore) || !now.Before(a.cert.NotAfter) {
		return nil, errors.New("enrollment CA is outside its validity period")
	}
	number, err := serial()
	if err != nil {
		return nil, err
	}
	end := now.Add(7 * 24 * time.Hour)
	if end.After(a.cert.NotAfter) {
		end = a.cert.NotAfter
	}
	template := &x509.Certificate{SerialNumber: number, Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Minute), NotAfter: end, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usage}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	if len(clusterID) == 1 {
		template.URIs = []*url.URL{{Scheme: "urn", Opaque: "mlx-mesh:cluster:" + clusterID[0]}}
	}
	return x509.CreateCertificate(rand.Reader, template, a.cert, key, a.key)
}

func (a Authority) ServerCertificate(host string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := a.issue("Mesh enrollment", host, key.Public(), []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(cert)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{cert}, PrivateKey: key, Leaf: leaf}, nil
}

// OwnerCredentials renews an owner certificate while retaining its peer key.
func (a Authority) OwnerCredentials(name, address, clusterID string, existing []byte) (cert, key []byte, err error) {
	var private ed25519.PrivateKey
	if len(existing) == 0 {
		_, private, err = ed25519.GenerateKey(rand.Reader)
	} else {
		block, _ := pem.Decode(existing)
		if block == nil {
			return nil, nil, errors.New("invalid owner peer key")
		}
		var parsed any
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		private, _ = parsed.(ed25519.PrivateKey)
	}
	if err != nil || len(private) != ed25519.PrivateKeySize {
		return nil, nil, errors.New("owner peer key must be Ed25519")
	}
	var membership []string
	if clusterID != "" {
		membership = []string{clusterID}
	}
	raw, err := a.issue(name, address, private.Public(), []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, membership...)
	if err != nil {
		return nil, nil, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), nil
}
