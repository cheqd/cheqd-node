package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/stretchr/testify/require"

	clienttx "github.com/cosmos/cosmos-sdk/client/tx"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/testutil/mock"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
)

// TestCheckTxRejectsExpiredTimeoutHeight is the regression test for
// GHSA-m5cv-cwvp-25hg. It runs the app's full ante chain, because the oracle
// PrepareProposal handler forwards CometBFT's txs without validating them again:
// CheckTx and ReCheckTx are the only places an expired tx can be stopped before
// it reserves block gas without paying a fee.
func TestCheckTxRejectsExpiredTimeoutHeight(t *testing.T) {
	priv := secp256k1.GenPrivKey()
	addr := sdk.AccAddress(priv.PubKey().Address())
	acc := authtypes.NewBaseAccount(addr, priv.PubKey(), 0, 0)
	balance := banktypes.Balance{
		Address: addr.String(),
		Coins:   sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(1_000_000_000_000_000))),
	}

	pubKey, err := mock.NewPV().GetPubKey()
	require.NoError(t, err)
	valSet := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(pubKey, 1)})

	app, genesisState := setup(true, 5)
	genesisState, err = simtestutil.GenesisStateWithValSet(
		app.AppCodec(), genesisState, valSet, []authtypes.GenesisAccount{acc}, balance,
	)
	require.NoError(t, err)
	stateBytes, err := json.Marshal(genesisState)
	require.NoError(t, err)

	genesisTime := time.Now().UTC()
	_, err = app.InitChain(&abci.RequestInitChain{
		ConsensusParams: DefaultConsensusParams,
		AppStateBytes:   stateBytes,
		Time:            genesisTime,
		InitialHeight:   1,
	})
	require.NoError(t, err)

	commitBlock := func(height int64, txs ...[]byte) *abci.ResponseFinalizeBlock {
		t.Helper()
		res, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             height,
			Time:               genesisTime.Add(time.Duration(height) * time.Second),
			NextValidatorsHash: valSet.Hash(),
			Txs:                txs,
		})
		require.NoError(t, err)
		_, err = app.Commit()
		require.NoError(t, err)
		return res
	}

	// Every tx declares the whole block gas limit, as the attack does.
	newTx := func(timeoutHeight uint64) []byte {
		t.Helper()
		account := app.AccountKeeper.GetAccount(app.NewContext(true), addr)
		signMode := signing.SignMode_SIGN_MODE_DIRECT

		builder := app.TxConfig().NewTxBuilder()
		require.NoError(t, builder.SetMsgs(banktypes.NewMsgSend(
			addr, addr, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1)),
		)))
		builder.SetGasLimit(uint64(DefaultConsensusParams.Block.MaxGas))
		builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 100_000_000_000)))
		builder.SetTimeoutHeight(timeoutHeight)
		require.NoError(t, builder.SetSignatures(signing.SignatureV2{
			PubKey:   priv.PubKey(),
			Data:     &signing.SingleSignatureData{SignMode: signMode},
			Sequence: account.GetSequence(),
		}))

		sig, err := clienttx.SignWithPrivKey(context.Background(), signMode, authsigning.SignerData{
			Address:       addr.String(),
			ChainID:       app.ChainID(),
			AccountNumber: account.GetAccountNumber(),
			Sequence:      account.GetSequence(),
			PubKey:        priv.PubKey(),
		}, builder, priv, app.TxConfig(), account.GetSequence())
		require.NoError(t, err)
		require.NoError(t, builder.SetSignatures(sig))

		txBytes, err := app.TxConfig().TxEncoder()(builder.GetTx())
		require.NoError(t, err)
		return txBytes
	}

	checkTx := func(txBytes []byte, checkType abci.CheckTxType) *abci.ResponseCheckTx {
		t.Helper()
		res, err := app.CheckTx(&abci.RequestCheckTx{Tx: txBytes, Type: checkType})
		require.NoError(t, err)
		return res
	}

	requireExpired := func(res *abci.ResponseCheckTx) {
		t.Helper()
		require.Equal(t, sdkerrors.ErrTxTimeoutHeight.Codespace(), res.Codespace, res.Log)
		require.Equal(t, sdkerrors.ErrTxTimeoutHeight.ABCICode(), res.Code, res.Log)
	}

	commitBlock(1)

	// The last committed height is 1, so the tx could only run at height 2.
	requireExpired(checkTx(newTx(1), abci.CheckTxType_New))

	// A staggered timeout is valid now, but must be evicted on recheck once its
	// last possible height has been committed without it.
	staggered := newTx(2)
	res := checkTx(staggered, abci.CheckTxType_New)
	require.True(t, res.IsOK(), res.Log)
	commitBlock(2)
	requireExpired(checkTx(staggered, abci.CheckTxType_Recheck))

	// Execution is unchanged: a tx still runs in the block at its timeout height.
	valid := newTx(3)
	res = checkTx(valid, abci.CheckTxType_New)
	require.True(t, res.IsOK(), res.Log)
	finalizeRes := commitBlock(3, valid)
	require.Len(t, finalizeRes.TxResults, 1)
	require.True(t, finalizeRes.TxResults[0].IsOK(), finalizeRes.TxResults[0].Log)
}
