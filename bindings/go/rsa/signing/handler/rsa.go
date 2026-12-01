package handler

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"

	rsasigningv1 "ocm.software/open-component-model/bindings/go/rsa/signing/v1"
)

// signRSA signs dig using the requested RSA algorithm and hash.
func signRSA(algorithm rsasigningv1.SignatureAlgorithm, priv *rsa.PrivateKey, h crypto.Hash, dig []byte) ([]byte, error) {
	switch algorithm {
	case rsasigningv1.AlgorithmRSASSAPSS:
		return rsa.SignPSS(rand.Reader, priv, h, dig, nil)
	case rsasigningv1.AlgorithmRSASSAPKCS1V15:
		return rsa.SignPKCS1v15(rand.Reader, priv, h, dig)
	default:
		return nil, ErrInvalidAlgorithm
	}
}

// verifyRSA verifies sig over dig using the requested RSA algorithm and hash.
func verifyRSA(algorithm rsasigningv1.SignatureAlgorithm, pub *rsa.PublicKey, h crypto.Hash, dig, sig []byte) error {
	switch algorithm {
	case rsasigningv1.AlgorithmRSASSAPSS:
		return rsa.VerifyPSS(pub, h, dig, sig, nil)
	case rsasigningv1.AlgorithmRSASSAPKCS1V15:
		return rsa.VerifyPKCS1v15(pub, h, dig, sig)
	default:
		return ErrInvalidAlgorithm
	}
}
