package accounts

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"
	"path/filepath"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
)

// The ends of the addresses that the provider knows.
const (
	samlCallback = "saml-callback"
	samlMetadata = "saml-metadata"
)

// SAML is a provider of SAML 2.0, which knows other users.
type SAML struct {
	Access
	// Metadata describes the provider: its address and what it signs with. It comes from MetadataURL
	// or MetadataFile.
	MetadataURL  *url.URL
	MetadataFile string
	// ACS is the address of the program where the browser sends what the provider signed.
	ACS *url.URL
	// EntityID is the name of the program for the provider.
	EntityID string
	// NameAttribute is where the name of the person is, instead of the NameID.
	NameAttribute   string
	GroupsAttribute string
	// CertificateFile and KeyFile sign the requests, and decrypt the answers.
	CertificateFile, KeyFile string
	TLS                      httpclient.TLS
}

func parseSAML(p *document.Parser, directory, program string, n *yaml.Node) *SAML {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &SAML{GroupsAttribute: "groups"}
	var metadata, acs string
	var tls *yaml.Node
	access := newAccessFields(&c.Access)
	found := p.Fields(n, "saml", access.with(map[string]any{
		"metadata_url": &metadata, "metadata_file": &c.MetadataFile, "acs_url": &acs, "entity_id": &c.EntityID,
		"name_attribute": &c.NameAttribute, "groups_attribute": &c.GroupsAttribute,
		"certificate_file": &c.CertificateFile, "key_file": &c.KeyFile, "tls": &tls,
	}))
	if len(found) == 0 {
		return c // Reported, or empty.
	}
	access.check(p, "saml", n, found)
	p.Exclusive(found, "metadata_url", "metadata_file")
	switch {
	case metadata != "":
		c.MetadataURL = secureAddress(p, n, found, "metadata_url", metadata)
	case c.MetadataFile == "":
		p.Errorf(n, "saml needs metadata_url or metadata_file, which describes the provider")
	}
	if c.ACS = callbackAddress(p, n, found, "acs_url", acs, program, samlCallback); c.ACS != nil && c.EntityID == "" {
		c.EntityID = rootOf(c.ACS) + "api/" + program + "/v1/" + samlMetadata
	}
	if c.GroupsAttribute == "" {
		p.Errorf(found["groups_attribute"], "groups_attribute must not be empty")
	}
	if (c.CertificateFile == "") != (c.KeyFile == "") {
		p.Errorf(n, "certificate_file and key_file must be set together")
	}
	for _, file := range []*string{&c.MetadataFile, &c.CertificateFile, &c.KeyFile} {
		if *file != "" && !filepath.IsAbs(*file) {
			*file = filepath.Join(directory, *file)
		}
	}
	c.TLS = parseCertificates(p, directory, tls)
	return c
}

func (c *SAML) check() error {
	_, _, err := c.key()
	if c.MetadataFile != "" {
		_, fileErr := c.readMetadata()
		err = errors.Join(err, fileErr)
	}
	_, tlsErr := c.TLS.Load()
	return errors.Join(err, tlsErr)
}

// key returns nothing if the requests are not signed.
func (c *SAML) key() (crypto.Signer, *x509.Certificate, error) {
	if c.KeyFile == "" {
		return nil, nil, nil
	}
	pair, err := tls.LoadX509KeyPair(c.CertificateFile, c.KeyFile)
	if err != nil {
		return nil, nil, err
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok || signatureOf(signer) == "" {
		return nil, nil, errors.New(c.KeyFile + ": the key must be RSA or ECDSA")
	}
	return signer, pair.Leaf, nil
}
