package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type dynamoShipments struct {
	client *dynamodb.Client
	table  string
}

func shipmentPK(key string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "shipment#" + key}}
}

func newDynamoShipments(ctx context.Context, table string) (shipments, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithHTTPClient(
		awshttp.NewBuildableClient().WithTimeout(time.Second)))
	if err != nil {
		return nil, err
	}
	d := dynamoShipments{dynamodb.NewFromConfig(cfg), table}
	// 権限や表の名前の誤りを、注文を受ける前に見つける
	_, err = d.client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &d.table, Key: shipmentPK("startup-check")})
	return d, err
}

func (d dynamoShipments) decide(ctx context.Context, key, outcome string) (string, error) {
	item := shipmentPK(key)
	item["outcome"] = &types.AttributeValueMemberS{Value: outcome}
	item["expires_at"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(time.Now().Add(shipmentTTL).Unix(), 10)}
	_, err := d.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &d.table, Item: item,
		ConditionExpression:                 aws.String("attribute_not_exists(pk)"),
		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	})
	var exists *types.ConditionalCheckFailedException
	if !errors.As(err, &exists) {
		return outcome, err
	}
	earlier, ok := exists.Item["outcome"].(*types.AttributeValueMemberS)
	if !ok {
		return "", errors.New("the shipment record has no outcome")
	}
	return earlier.Value, nil
}
